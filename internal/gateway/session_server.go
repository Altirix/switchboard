package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/state"
)

// This file is a session's server process: its start on the first call that needs it, its messages, and a restart.

// bind gives the session's server process, and starts it when the session is new (docs/design.md, section 5.1,
// step 4).
func (s *Session) bind(ctx context.Context) (*child.Process, error) {
	s.bindLock.Lock()
	defer s.bindLock.Unlock()
	s.mu.Lock()
	st, proc := s.state, s.proc
	if st == StateNew {
		// The end path cancels the start through binding, so a server that hangs in initialize stops with the session.
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		s.binding = cancel
	}
	s.mu.Unlock()
	switch st {
	case StateBound:
		return proc, nil
	case StateBroken:
		return nil, errStopped
	case StateNew:
	default:
		return nil, errGone
	}
	proc, err := s.start(ctx)
	s.mu.Lock()
	s.binding = nil
	left := s.state != StateNew
	if err == nil && !left {
		s.state, s.proc = StateBound, proc
	}
	s.mu.Unlock()
	switch {
	case left && err == nil:
		proc.Stop(s.grace())
		return nil, errGone
	case left:
		return nil, errGone
	case err != nil:
		return nil, err
	}
	go s.watch(proc)
	s.srv.opt.Log.Info("session bind", "session", s.id, "project", s.project.Name)
	return proc, nil
}

// prepare makes the session's folders and runs the capabilities' Prepare hooks, once for the session.
func (s *Session) prepare(ctx context.Context) error {
	if locked(&s.mu, func() bool { return s.prepared }) {
		return nil
	}
	// The server's folders are open to the group, so a server that the runner starts as another user of the group
	// can use them. The gateway's umask decides: without the runner, it is 077.
	for _, d := range []string{s.Dir(), filepath.Join(s.Dir(), "work"), s.Home()} {
		if err := os.MkdirAll(d, 0o770); err != nil { //nolint:gosec // G301: see above.
			return fmt.Errorf("session directory: %w", err)
		}
	}
	if err := os.MkdirAll(s.PrivateDir(), 0o700); err != nil {
		return fmt.Errorf("session directory: %w", err)
	}
	for name, p := range hooks[Preparer](s.project.kind.caps) {
		if err := p.Prepare(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	s.mu.Lock()
	s.prepared = true
	rec := sessionRecord{ID: s.id, Project: s.project.Name, Endpoint: s.endpoint.name, Client: s.client, Version: s.version, Created: s.created.UTC(), Workdir: s.workdir}
	s.mu.Unlock()
	return s.srv.opt.State.Update(ctx, func(tx *state.Tx) error { return sessionRecords.Put(tx, s.id, rec) })
}

// start runs the server process in the session's work directory and replays the client's initialize to it.
func (s *Session) start(ctx context.Context) (*child.Process, error) {
	if err := s.prepare(ctx); err != nil {
		return nil, err
	}
	proc, err := startServer(s.fromChild, func(onMessage func(jsonrpc.Message)) (*child.Process, error) {
		return s.spawn(ctx, child.Spec{
			Stderr:    &logWriter{log: s.srv.opt.Log, session: s.id},
			OnMessage: onMessage,
			OnBadLine: func(line []byte) {
				s.srv.opt.Log.Warn("server wrote a line that is not JSON-RPC", "session", s.id, "line", truncate(line))
			},
		})
	})
	if err != nil {
		return nil, err
	}
	params, err := replayParams(s.init, s.version)
	if err == nil {
		var resp jsonrpc.Message
		resp, err = proc.Call(ctx, "initialize", params)
		if err == nil && resp.Error != nil {
			err = resp.Error
		}
	}
	if err == nil {
		err = proc.Send(ctx, jsonrpc.NewNotification("notifications/initialized", nil))
	}
	if err != nil {
		proc.Stop(s.grace())
		return nil, fmt.Errorf("initialize: %w", err)
	}
	return proc, nil
}

// startServer runs start with an OnMessage that gives each message of the new server to handle, with the server's
// process, so that handle can answer a request. The server may send one before start returns: it waits for that.
func startServer(handle func(*child.Process, jsonrpc.Message), start func(onMessage func(jsonrpc.Message)) (*child.Process, error)) (*child.Process, error) {
	var proc *child.Process
	started := make(chan struct{})
	defer close(started)
	var err error
	proc, err = start(func(m jsonrpc.Message) {
		<-started
		handle(proc, m)
	})
	return proc, err
}

// answerServer answers a request of a server that no client can answer, so the server does not wait for ever. MCP
// lets each side ping the other at any time, also before the handshake ends.
func (s *Server) answerServer(proc *child.Process, m jsonrpc.Message) {
	switch {
	case m.Kind() != jsonrpc.Request:
	case m.Method == "ping":
		_ = proc.Send(s.base, result(m.ID, map[string]any{}))
	default:
		_ = proc.Send(s.base, jsonrpc.NewError(m.ID, jsonrpc.CodeMethodNotFound, "the client has no open stream for server requests"))
	}
}

// spawn starts the session's sidecars and server, on the gateway's host or on the kind's remote runner. spec has the
// handlers of the server's messages.
func (s *Session) spawn(ctx context.Context, spec child.Spec) (*child.Process, error) {
	if s.project.kind.runs != "" {
		return s.startRemote(ctx, spec)
	}
	pl := s.place()
	if err := s.startSidecars(ctx, pl); err != nil {
		return nil, err
	}
	argv, env := pl.Expand(s.endpoint.server.Command, s.endpoint.server.Env)
	spec.Path, spec.Args, spec.Dir, spec.Env = argv[0], argv[1:], pl.Workdir, env
	return child.Start(spec)
}

// replayParams are the client's initialize params with the version that the gateway agreed with the client.
// Params of null leave the map empty, not nil.
func replayParams(init json.RawMessage, version string) (json.RawMessage, error) {
	p := map[string]json.RawMessage{}
	if err := json.Unmarshal(init, &p); err != nil {
		return nil, fmt.Errorf("client params: %w", err)
	}
	p["protocolVersion"], _ = json.Marshal(version) // A string always encodes.
	return json.Marshal(p)
}

// place is what the session's processes on the gateway's host learn about it.
func (s *Session) place() *runner.Session {
	return &runner.Session{
		ID: s.id, Project: s.project.Name, Endpoint: s.endpoint.name, Client: s.client, Workdir: s.Workdir(), Home: s.Home(),
		Samples: filepath.Join(s.ProjectDir(), "samples"), Sockets: runner.SocketDir(s.srv.cfg.StateDir, s.id), Sidecars: s.project.kind.Sidecars,
	}
}

// watch marks the session broken when its server process exits by itself (docs/design.md, section 5.6, step 4).
func (s *Session) watch(proc *child.Process) {
	<-proc.Done()
	s.mu.Lock()
	broke := s.proc == proc && s.state == StateBound
	if broke {
		s.state, s.proc = StateBroken, nil
	}
	s.mu.Unlock()
	if broke {
		s.srv.opt.Log.Warn("server process stopped", "session", s.id, "error", fmt.Sprint(proc.Err()))
	}
}

// fromChild passes a notification or a request from the server to the client's GET stream. A request that cannot
// reach the client gets an answer at once, so the server does not wait for ever.
func (s *Session) fromChild(proc *child.Process, m jsonrpc.Message) {
	b, err := jsonrpc.Encode([]jsonrpc.Message{m}, false)
	if err != nil {
		// A message that the read loop parsed always encodes.
		return
	}
	s.mu.Lock()
	sent, dropped := false, false
	if s.stream != nil {
		if s.streamBytes+len(b) > streamMaxBytes {
			// The client does not read its stream. Close it, so the client sees the loss and may open a new one.
			close(s.stream)
			s.stream, s.streamBytes, dropped = nil, 0, true
		} else {
			select {
			case s.stream <- b:
				s.streamBytes += len(b)
				sent = true
			default:
			}
		}
	}
	s.mu.Unlock()
	if dropped {
		s.Log().Warn("GET stream closed: the client did not read it and its buffer is full", "limit", streamMaxBytes)
	}
	if !sent {
		s.srv.answerServer(proc, m)
	}
}

// restart stops the server process. The next call that needs one starts a new one on the same work directory.
func (s *Session) restart() error {
	s.bindLock.Lock()
	defer s.bindLock.Unlock()
	s.mu.Lock()
	if s.state != StateBound && s.state != StateBroken {
		st := s.state
		s.mu.Unlock()
		return fmt.Errorf("cannot restart a session that is %s", st)
	}
	proc := s.proc
	s.state, s.proc = StateNew, nil
	s.mu.Unlock()
	if proc != nil {
		proc.Stop(s.grace())
	}
	s.stopSidecars()
	s.srv.opt.Log.Info("session restart", "session", s.id)
	return nil
}
