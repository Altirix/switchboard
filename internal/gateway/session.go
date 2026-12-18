package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// State is where a session is in its life (docs/design.md, section 5).
type State string

// The states of a session.
const (
	// StateNew has no server process yet. The first call that needs one binds the session.
	StateNew State = "new"
	// StateBound has a running server process.
	StateBound State = "bound"
	// StateBroken lost its server process. workspace_restart starts a new one.
	StateBroken State = "broken"
	// StateEnding runs the end path and refuses calls.
	StateEnding State = "ending"
	// StateParked ended, but a capability could not finish its end step, such as a push. The directory stays.
	StateParked State = "parked"
	// StateEnded is gone.
	StateEnded State = "ended"
)

var errClientCancelled = errors.New("the client cancelled the request")

// errEnding is the cause of a call that the end of its session cancels.
var errEnding = errors.New("the session is ending")

// Session is one MCP session and, once bound, its server process.
type Session struct {
	srv     *Server
	project *project
	// endpoint is the project's endpoint that the session was opened at. It gives the server and its tools.
	endpoint *endpoint
	id       string
	client   string
	// named is true when the edge named the client with X-MCP-Client. Only such a name counts for maxSessionsPerClient.
	named bool
	// scope is the scope that the edge named for the session, or "". Each request must come with the same scope.
	scope    string
	version  string
	init     json.RawMessage
	created  time.Time
	bindLock sync.Mutex

	mu       sync.Mutex
	state    State
	workdir  string
	prepared bool
	values   map[string]any
	proc     *child.Process
	// startedFor is the process that the Starters ran for.
	startedFor *child.Process
	lastActive time.Time
	running    int
	inflight   map[string]context.CancelCauseFunc
	// binding cancels the start of the server process while bind runs. The end path calls it.
	binding context.CancelCauseFunc
	stream  chan []byte
	// sidecars run while the session's server may need them. bindLock orders their start and stop.
	sidecars *sidecar.Group
	// streamBytes counts the bytes that wait in stream.
	streamBytes int
	calls       []Call
	// notices wait for the next tools/call result (notices.go).
	notices []string
	// following is set while the gateway reads the lines of the session's sidecars on a remote runner.
	following bool
}

func newSession(srv *Server, p *project, id, client, version string, init json.RawMessage) *Session {
	now := srv.opt.Now()
	return &Session{
		srv: srv, project: p, endpoint: p.kind.main(), id: id, client: bounded(client, maxClient), version: version, init: init, created: now,
		state: StateNew, lastActive: now, inflight: map[string]context.CancelCauseFunc{}, values: map[string]any{},
	}
}

func (s *Session) grace() time.Duration { return time.Duration(s.project.kind.StopGrace) }

// ID is the session id.
func (s *Session) ID() string { return s.id }

// Client is the client's name, made safe by bounded: from the edge's X-MCP-Client header, else from clientInfo.
func (s *Session) Client() string { return s.client }

// actor is the session's actor in the audit: scope:<name>, or client:<name>. The prefix keeps an agent's chosen name
// apart from an SSO user.
func (s *Session) actor() string {
	if s.scope != "" {
		return s.client
	}
	return "client:" + s.client
}

// Project is the session's project.
func (s *Session) Project() Project { return s.project.Project }

// ProjectDir is the project's folder in the state folder.
func (s *Session) ProjectDir() string { return s.project.dir(s.srv.cfg.StateDir) }

// Dir is the session's folder. It holds work and home.
func (s *Session) Dir() string { return filepath.Join(s.ProjectDir(), "sessions", s.id) }

// Home is the session's home folder, for the {home} template.
func (s *Session) Home() string { return filepath.Join(s.Dir(), "home") }

// Workdir is the server's working directory, for the {workspace} template.
func (s *Session) Workdir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workdir == "" {
		return filepath.Join(s.Dir(), "work")
	}
	return s.workdir
}

// SetWorkdir changes the working directory. Call it in Prepare.
func (s *Session) SetWorkdir(dir string) {
	s.mu.Lock()
	s.workdir = dir
	s.mu.Unlock()
}

// Value gives a capability's value for this session, or nil.
func (s *Session) Value(key string) any {
	return locked(&s.mu, func() any { return s.values[key] })
}

// SetValue keeps a capability's value for this session.
func (s *Session) SetValue(key string, v any) {
	s.mu.Lock()
	s.values[key] = v
	s.mu.Unlock()
}

// State is the session's state.
func (s *Session) State() State { return locked(&s.mu, func() State { return s.state }) }

// Parked reports whether the session ended parked. A Releaser reads it: Release runs before the state is final.
func (s *Session) Parked() bool {
	return locked(&s.srv.mu, func() bool { _, ok := s.srv.parked[s.id]; return ok })
}

// Log is the gateway's log.
func (s *Session) Log() *slog.Logger {
	return s.srv.opt.Log.With("session", s.id, "project", s.project.Name)
}

// idleFor is how long the session has had no message and no running call.
func (s *Session) idleFor(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running > 0 {
		return 0
	}
	return now.Sub(s.lastActive)
}

// active counts a POST that starts (+1) or ends (-1). Both are activity.
func (s *Session) active(delta int) {
	s.mu.Lock()
	s.running += delta
	s.lastActive = s.srv.opt.Now()
	s.mu.Unlock()
}

// leaving reports whether the session has started its end path, or finished it. A session that ended stays in the
// server's list until its end path takes the server's lock to remove it.
func (s *Session) leaving() bool {
	st := s.State()
	return st == StateEnding || st == StateEnded || st == StateParked
}

// locked runs f with mu held and gives its result.
func locked[T any](mu *sync.Mutex, f func() T) T {
	mu.Lock()
	defer mu.Unlock()
	return f()
}

// hooks yields the capabilities that implement the hook H, by name, in the kind's order.
func hooks[H any](caps []Capability) iter.Seq2[string, H] {
	return func(yield func(string, H) bool) {
		for _, c := range caps {
			if h, ok := c.(H); ok && !yield(c.Name(), h) {
				return
			}
		}
	}
}
