package gateway

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/state"
)

// This file is what the portal reads and does (docs/portal.md). It holds no HTTP.

// ErrNoSession is returned for a session id that the gateway does not know.
var ErrNoSession = errors.New("no such session")

// Call is one tools/call of a session, for the session's details page. It holds no arguments (docs/portal.md, PD12).
type Call struct {
	Time     time.Time     `json:"time"`
	Tool     string        `json:"tool"`
	Duration time.Duration `json:"duration"`
	Size     int           `json:"size"`
	// Result is "ok", "error" (the tool's result has isError) or "failed" (a JSON-RPC error).
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
	// Args are the call's arguments, cut to maxArgs. They stay out of the JSON: the portal shows them only after
	// the owner asks, and audits that (docs/portal.md, PD12).
	Args string `json:"-"`
	// ArgsSize is the size of the whole arguments, in bytes.
	ArgsSize int `json:"-"`
}

// maxCalls is how many calls a session keeps.
const maxCalls = 50

// The byte limits of the strings that an agent or its server chooses, and that the gateway keeps and the portal shows.
const (
	maxClient = 64
	maxTool   = 128
	maxDetail = 512
	maxArgs   = 2048
)

// bounded makes a string from an agent or its server safe to keep and show. It cuts s to at most n bytes, drops
// bytes that are not UTF-8, and makes each rune that is not printable a space. Bidi and zero-width runes are not
// printable.
func bounded(s string, n int) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(s[:min(len(s), n)], ""))
}

// SessionInfo is a session as the portal shows it.
type SessionInfo struct {
	Status
	// Reason is why a parked session ended, and Error is the end step that failed.
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
	// Ended is when a parked session ended. DeleteAfter is when the gateway deletes it, or zero when it keeps it.
	Ended       time.Time `json:"ended,omitzero"`
	DeleteAfter time.Time `json:"deleteAfter,omitzero"`
	Calls       []Call    `json:"calls,omitempty"`
	// Notices are the notices that wait for the agent's next call, oldest first.
	Notices []string `json:"notices,omitempty"`
}

// Branch gives the session's branch from the workspace capability's status, or "".
func (i SessionInfo) Branch() string {
	if ws, ok := i.Capabilities["workspace"].(map[string]any); ok {
		if b, ok := ws["branch"].(string); ok {
			return b
		}
	}
	return ""
}

func (s *Session) recordCall(c Call) {
	s.mu.Lock()
	s.calls = appendCapped(s.calls, c, maxCalls)
	s.mu.Unlock()
}

// appendCapped appends v, and drops the oldest entry when the slice holds limit entries.
func appendCapped[T any](s []T, v T, limit int) []T {
	s = append(s, v)
	return s[max(0, len(s)-limit):] // The next growth of the slice drops the entries before it.
}

func (s *Session) info() SessionInfo {
	st := s.status()
	var notices []string
	calls := locked(&s.mu, func() []Call { notices = slices.Clone(s.notices); return slices.Clone(s.calls) })
	slices.Reverse(calls)
	return SessionInfo{Status: st, Calls: calls, Notices: notices}
}

// Sessions gives the live and parked sessions of a project, or of every project when project is "". Parked
// sessions come first, then the most recently active.
func (s *Server) Sessions(project string) []SessionInfo {
	var out []SessionInfo
	for _, sess := range s.all() {
		if project == "" || sess.project.Name == project {
			out = append(out, sess.info())
		}
	}
	s.mu.Lock()
	for _, p := range s.parked {
		if project == "" || p.Project == project {
			out = append(out, p)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b SessionInfo) int {
		if pa, pb := a.State == StateParked, b.State == StateParked; pa != pb {
			if pa {
				return -1
			}
			return 1
		}
		return cmp.Or(b.LastActive.Compare(a.LastActive), cmp.Compare(a.Session, b.Session))
	})
	return out
}

// SessionByID gives one live or parked session.
func (s *Server) SessionByID(id string) (SessionInfo, error) {
	s.mu.Lock()
	sess, live := s.sessions[id]
	p, parked := s.parked[id]
	s.mu.Unlock()
	switch {
	case live:
		return sess.info(), nil
	case parked:
		return p, nil
	}
	return SessionInfo{}, ErrNoSession
}

// EndSession starts the end path of a live session, with a WIP commit and push, and returns at once.
func (s *Server) EndSession(id, reason string) error {
	sess := s.session(id)
	if sess == nil {
		return ErrNoSession
	}
	sess.endLater(reason)
	return nil
}

// RestartSession stops a live session's server process. The next call starts a new one.
func (s *Server) RestartSession(id string) error {
	sess := s.session(id)
	if sess == nil {
		return ErrNoSession
	}
	return sess.restart()
}

// DiscardParked deletes a parked session's directory, and its work with it.
func (s *Server) DiscardParked(id string) error {
	s.mu.Lock()
	p, ok := s.parked[id]
	delete(s.parked, id)
	s.mu.Unlock()
	if !ok {
		return ErrNoSession
	}
	return s.removeSession(filepath.Join(s.cfg.StateDir, "projects", p.Project), id)
}

func (s *Server) park(sess *Session, reason string, err error) {
	info := sess.info()
	info.State = StateParked
	info.Reason, info.Error, info.Ended = reason, err.Error(), s.opt.Now().UTC()
	s.keepParked(sess.id, info)
	if err := s.opt.State.Update(s.base, func(tx *state.Tx) error { return parkedSessions.Put(tx, sess.id, info) }); err != nil {
		s.opt.Log.Error("cannot save the parked session", "session", sess.id, "error", err.Error())
	}
}

// KindInfo is a kind as the portal shows it: read-only, from the config (docs/portal.md, PD20).
type KindInfo struct {
	Name string `json:"name"`
	Kind
	// Tools is the number of tools from the probe, and Live the number of live sessions.
	Tools int `json:"tools"`
	Live  int `json:"live"`
	// Limits are the limits of the kind's units, when the gateway has the runner.
	Limits *KindLimits `json:"limits,omitempty"`
	// Runner is the remote runner of the kind, or empty when the kind runs on the gateway's host.
	Runner string `json:"runner,omitempty"`
}

// Kinds gives every kind, sorted by name.
func (s *Server) Kinds() []KindInfo {
	live := map[string]int{}
	for _, sess := range s.all() {
		live[sess.project.Kind]++
	}
	out := make([]KindInfo, 0, len(s.kinds))
	for _, name := range s.cfg.KindNames() {
		k := s.kinds[name]
		info := KindInfo{Name: name, Kind: k.Kind, Tools: len(k.main().listedTools()), Live: live[name], Runner: k.runner}
		if l, ok := s.KindLimits(name); ok {
			info.Limits = &l
		}
		out = append(out, info)
	}
	return out
}

// Live gives the number of live sessions of a project.
func (s *Server) Live(project string) int { return s.Drained(project).Live }

// AuditEntry is one line of the audit log (docs/design.md, section 12.4).
type AuditEntry struct {
	Time  time.Time `json:"ts"`
	Actor string    `json:"actor"`
	// User is the user of the actor's OAuth token, as the hub's check found it.
	User    string `json:"user,omitempty"`
	Project string `json:"project,omitempty"`
	Session string `json:"session,omitempty"`
	Action  string `json:"action"`
	Target  string `json:"target,omitempty"`
	Result  string `json:"result"`
	Detail  string `json:"detail,omitempty"`
}

// maxAudit is how many audit entries the gateway keeps in memory for the portal. The file keeps all.
const maxAudit = 1000

type auditLog struct {
	mu      sync.Mutex
	path    string
	entries []AuditEntry
}

// Audit appends an entry to <stateDir>/audit/audit.jsonl and to the log.
func (s *Server) Audit(e AuditEntry) {
	if e.Time.IsZero() {
		e.Time = s.opt.Now().UTC()
	}
	if e.Result == "" {
		e.Result = "ok"
	}
	s.opt.Log.Info("audit", "actor", logtext.Clean(e.Actor), "user", logtext.Clean(e.User), "project", logtext.Clean(e.Project), "session", e.Session,
		"action", e.Action, "target", logtext.Clean(e.Target), "result", logtext.Clean(e.Result), "detail", logtext.Clean(e.Detail))
	a := s.audit
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = appendCapped(a.entries, e, maxAudit)
	if err := appendLine(a.path, e); err != nil {
		s.opt.Log.Error("cannot write the audit log", "error", err.Error())
	}
}

func appendLine(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // The path is in the config's state folder.
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// AuditTail gives up to n audit entries, newest first, that match keep. A nil keep keeps all.
func (s *Server) AuditTail(n int, keep func(AuditEntry) bool) []AuditEntry {
	a := s.audit
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []AuditEntry
	for i := len(a.entries) - 1; i >= 0 && len(out) < n; i-- {
		if keep == nil || keep(a.entries[i]) {
			out = append(out, a.entries[i])
		}
	}
	return out
}

// maxAuditLine is the longest line that load reads. An entry holds texts of requests and errors, which can be longer.
const maxAuditLine = 1 << 20

// load reads the newest entries of the audit file into memory. A longer or a broken line stays in the file only: it
// must not stop the start.
func (a *auditLog) load() error {
	f, err := os.Open(a.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	br := bufio.NewReaderSize(f, maxAuditLine)
	for cut := false; ; {
		line, more, err := br.ReadLine()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var e AuditEntry
		if !cut && !more && json.Unmarshal(line, &e) == nil {
			a.entries = appendCapped(a.entries, e, maxAudit)
		}
		cut = more
	}
}
