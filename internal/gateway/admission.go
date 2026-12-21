package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// This file is admission control and drain (docs/design.md, sections 11.2 and 5.7).

// errDraining refuses a new session while the gateway drains.
var errDraining = errors.New("the gateway is draining before a reset; no new session starts until the owner resumes it")

// admit adds a new session when the project's cap and the memory budget allow it. At the cap, it ends the session
// that has been idle longest, if it has been idle longer than its kind's evictAfterIdle. Otherwise it refuses, and the
// error names the live sessions.
func (s *Server) admit(sess *Session) (int, error) {
	s.mu.Lock()
	if err := s.drainRefusal(sess.project.Name); err != nil {
		s.mu.Unlock()
		return CodeDraining, err
	}
	// The owner may have changed or removed the project after the request looked it up. The session starts with the
	// project as it is now.
	cur := s.projects[sess.project.Name]
	if cur == nil || cur.kind != sess.project.kind {
		s.mu.Unlock()
		return jsonrpc.CodeInvalidRequest, fmt.Errorf("project %s: not found", sess.project.Name)
	}
	sess.project = cur
	// A reserve above the whole budget never fits. Refuse before the loop, which would evict idle sessions for nothing.
	if k := sess.project.kind; s.cfg.MemoryBudget > 0 && k.MemoryReserve > s.cfg.MemoryBudget {
		s.mu.Unlock()
		return CodeNoMemory, fmt.Errorf("kind %s reserves %d MiB, above the whole memory budget of %d MiB. Ask the owner to fix the config",
			k.name, k.MemoryReserve>>20, s.cfg.MemoryBudget>>20)
	}
	for {
		code, scope := s.overLimit(sess)
		if code == 0 {
			if _, used := s.parked[sess.id]; used || s.sessions[sess.id] != nil {
				s.mu.Unlock()
				return CodeSessionLimit, errors.New("the new session's handle is in use: initialize again")
			}
			sess.secret = newSecret(sess.id)
			s.sessions[sess.id] = sess
			s.mu.Unlock()
			return 0, nil
		}
		victim := s.idlest(scope)
		if victim == nil {
			s.mu.Unlock()
			return code, s.refusal(code, sess, scope)
		}
		victim.endLater("evicted")
	}
}

// overLimit reports which limit the new session would break, and the sessions that hold it. It needs s.mu. It
// counts first, and lists the sessions only when a limit breaks, so that a start under the limits makes no list.
func (s *Server) overLimit(start *Session) (int, []*Session) {
	p := start.project
	var mine, client int
	var reserved int64
	for _, sess := range s.sessions {
		if sess.leaving() {
			continue
		}
		reserved += sess.project.kind.MemoryReserve
		if sess.project.Name == p.Name {
			mine++
		}
		if start.sameClient(sess) {
			client++
		}
	}
	switch {
	case s.cfg.MaxSessionsPerClient > 0 && client >= s.cfg.MaxSessionsPerClient:
		return CodeClientLimit, s.holding(start.sameClient)
	case mine >= p.MaxSessions:
		return CodeSessionLimit, s.holding(func(sess *Session) bool { return sess.project.Name == p.Name })
	case s.cfg.MemoryBudget > 0 && reserved+p.kind.MemoryReserve > s.cfg.MemoryBudget:
		return CodeNoMemory, s.holding(func(*Session) bool { return true })
	}
	return 0, nil
}

// sameClient reports whether other is a session of the same client as s, as named by the edge. A name from clientInfo
// is the agent's choice, so it never counts: an agent could take another client's name and fill its limit.
func (s *Session) sameClient(other *Session) bool {
	return s.edge.named() && other.edge.named() && s.limitName() == other.limitName()
}

// limitName is the name that maxSessionsPerClient counts: the user of the OAuth token, with
// sessionsPerClientBy "user", or else the client.
func (s *Session) limitName() string {
	if s.srv.cfg.SessionsPerClientBy == ClientByUser && s.edge.user != "" {
		return "user:" + s.edge.user
	}
	return s.client
}

// holding lists the sessions that are not leaving and that keep accepts. It needs s.mu.
func (s *Server) holding(keep func(*Session) bool) []*Session {
	var out []*Session
	for _, sess := range s.sessions {
		if !sess.leaving() && keep(sess) {
			out = append(out, sess)
		}
	}
	return out
}

// idlest gives the session idle longest among those idle longer than their kind's evictAfterIdle, or nil.
func (s *Server) idlest(scope []*Session) *Session {
	now := s.opt.Now()
	idle := slices.DeleteFunc(slices.Clone(scope), func(sess *Session) bool {
		return sess.idleFor(now) < time.Duration(sess.project.kind.EvictAfterIdle)
	})
	if len(idle) == 0 {
		return nil
	}
	return slices.MaxFunc(idle, func(a, b *Session) int { return cmp.Compare(a.idleFor(now), b.idleFor(now)) })
}

// refusal says why a new session cannot start, which sessions hold the place, and when to try again.
func (s *Server) refusal(code int, start *Session, scope []*Session) error {
	p := start.project
	now := s.opt.Now()
	slices.SortFunc(scope, func(a, b *Session) int { return cmp.Compare(a.idleFor(now), b.idleFor(now)) })
	live := make([]string, 0, len(scope))
	retry := time.Duration(math.MaxInt64)
	others := 0
	for _, sess := range scope {
		idle := sess.idleFor(now)
		retry = min(retry, time.Duration(sess.project.kind.EvictAfterIdle)-idle)
		// The agent may name the sessions of its project and its own. Another project may be in no scope of the agent.
		if sess.project.Name != p.Name && !start.sameClient(sess) {
			others++
			continue
		}
		live = append(live, fmt.Sprintf("%s on %s (idle %s)", sess.client, cmp.Or(sess.info().Branch(), sess.project.Name), idle.Round(time.Second)))
	}
	if others > 0 {
		live = append(live, fmt.Sprintf("%d of other projects", others))
	}
	var what string
	switch code {
	case CodeClientLimit:
		what = fmt.Sprintf("client %s has its limit of %d sessions", start.limitName(), s.cfg.MaxSessionsPerClient)
	case CodeNoMemory:
		what = fmt.Sprintf("the sessions reserve the memory budget of %d MiB", s.cfg.MemoryBudget>>20)
	default:
		what = fmt.Sprintf("project %s has its limit of %d sessions", p.Name, p.MaxSessions)
	}
	if len(scope) == 0 {
		// No session holds the place, so no eviction can free it, and there is no time to name.
		return fmt.Errorf("%s. No live session holds it. Ask the owner to check the limits", what)
	}
	return fmt.Errorf("%s. Live: %s. Try again in %s, or ask the owner to end a session",
		what, strings.Join(live, "; "), max(retry, time.Second).Round(time.Second))
}

// drainRefusal says why a new session of the project cannot start while a drain runs, or gives nil. It needs s.mu.
func (s *Server) drainRefusal(project string) error {
	switch {
	case s.draining:
		return errDraining
	case s.drainingProjects[project]:
		return fmt.Errorf("project %s is draining; no new session of it starts until the owner resumes it", project)
	}
	return nil
}

// DrainStatus is what the portal shows while the gateway or a project drains.
type DrainStatus struct {
	Draining bool `json:"draining"`
	// HostDrains is true, for a project, when the whole host drains. Resume the host to let the project start again.
	HostDrains bool `json:"hostDrains,omitempty"`
	// Live counts the sessions that have not ended yet, and Parked the sessions whose end step failed.
	Live   int `json:"live"`
	Parked int `json:"parked"`
}

// Drain stops new sessions and ends each live session with its WIP push (docs/design.md, section 5.7). With an empty
// project it drains the whole host, else only that project. It returns at once. Resume undoes it.
func (s *Server) Drain(project string) error {
	s.mu.Lock()
	switch {
	case project == "":
		s.draining = true
	case s.projects[project] == nil:
		s.mu.Unlock()
		return fmt.Errorf("project %s: not found", project)
	default:
		s.drainingProjects[project] = true
	}
	s.mu.Unlock()
	for _, sess := range s.all() {
		if project != "" && sess.project.Name != project {
			continue
		}
		sess.endLater("drain")
	}
	return nil
}

// Resume lets new sessions start again after a drain of the host (empty project) or of one project.
func (s *Server) Resume(project string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if project == "" {
		s.draining = false
		return
	}
	delete(s.drainingProjects, project)
}

// Safe reports whether the host or project can reset: it drains, and no session is live or parked.
func (d DrainStatus) Safe() bool { return d.Draining && d.Live == 0 && d.Parked == 0 }

// Drained gives the state of the drain of the host (empty project) or of one project.
func (s *Server) Drained(project string) DrainStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if project == "" {
		return DrainStatus{Draining: s.draining, Live: len(s.sessions), Parked: len(s.parked)}
	}
	live, parked := s.countIn(project)
	return DrainStatus{Draining: s.draining || s.drainingProjects[project], HostDrains: s.draining, Live: live, Parked: parked}
}

// countIn counts the live and the parked sessions of a project. It needs s.mu. It compares names, not pointers: a
// session keeps the project as it was when the session started, and an edit puts a new one in the table.
func (s *Server) countIn(project string) (live, parked int) {
	for _, sess := range s.sessions {
		if sess.project.Name == project {
			live++
		}
	}
	for _, info := range s.parked {
		if info.Project == project {
			parked++
		}
	}
	return live, parked
}
