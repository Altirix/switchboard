package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	proc, err := s.spawn(ctx, child.Spec{
		Stderr:    &logWriter{log: s.srv.opt.Log, session: s.id},
		OnMessage: s.fromChild,
		OnBadLine: func(line []byte) {
			s.srv.opt.Log.Warn("server wrote a line that is not JSON-RPC", "session", s.id, "line", truncate(line))
		},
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

// spawn starts the session's sidecars and server, on the gateway's host or on the kind's remote runner. spec has the
// handlers of the server's messages.
func (s *Session) spawn(ctx context.Context, spec child.Spec) (*child.Process, error) {
	if s.project.kind.runner != "" {
		return s.startRemote(ctx, spec)
	}
	expand := templates(s.id, s.project.Name, s.Workdir(), s.Home(), s.project.kind.sockets(SocketDir(s.srv.cfg.StateDir, s.id)))
	if err := s.startSidecars(ctx, expand); err != nil {
		return nil, err
	}
	req := s.runnerRequest(ctx)
	spec.Path, spec.Args, spec.Dir, spec.Env = s.endpoint.server.Command[0], expandAll(expand, s.endpoint.server.Command[1:]), s.Workdir(), s.env(expand)
	return s.srv.startServer(ctx, req, spec, s.grace())
}

// runnerRequest is the runner's request for a unit of the session. The runner takes the command from its own config.
func (s *Session) runnerRequest(ctx context.Context) runner.Request {
	return runner.Request{
		Kind: s.project.Kind, Project: s.project.Name, Session: s.id, Endpoint: s.endpoint.name, Client: s.client,
		Workdir: s.Workdir(), Locked: s.locked(ctx), Limits: s.srv.spawnLimits(s.project.Project),
	}
}

// startServer starts a server as a child process with spec, or through the runner when the config has one. req
// names the server for the runner, which takes its command from its own config.
func (s *Server) startServer(ctx context.Context, req runner.Request, spec child.Spec, grace time.Duration) (*child.Process, error) {
	if s.cfg.Runner == nil {
		return child.Start(spec)
	}
	req.Grace = grace
	return runner.Start(ctx, s.cfg.Runner.Socket, req, spec)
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

// templates replaces {session}, {project}, {workspace}, {home} and {sidecar.<name>.socket} (docs/design.md, section
// 3, rule 3).
func templates(session, project, work, home string, sockets map[string]string) func(string) string {
	pairs := make([]string, 0, 8+2*len(sockets))
	pairs = append(pairs, "{session}", session, "{project}", project, "{workspace}", work, "{home}", home)
	for name, path := range sockets {
		pairs = append(pairs, "{sidecar."+name+".socket}", path)
	}
	return strings.NewReplacer(pairs...).Replace
}

// expandAll gives each string of list with the templates replaced.
func expandAll(expand func(string) string, list []string) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, expand(a))
	}
	return out
}

// env is the endpoint's environment, with templates replaced, and the session's variables, sorted so the order does
// not change.
func (s *Session) env(expand func(string) string) []string {
	vars := map[string]string{}
	for k, v := range s.endpoint.server.Env {
		vars[k] = expand(v)
	}
	maps.Copy(vars, s.envVars())
	return environ(vars)
}

// envVars are the session's SWITCHBOARD_ variables, with SWITCHBOARD_SIDECAR_<NAME> for the socket of each sidecar.
func (s *Session) envVars() map[string]string {
	vars := sidecarVars(s.project.kind.sockets(SocketDir(s.srv.cfg.StateDir, s.id)))
	vars["SWITCHBOARD_SESSION"] = s.id
	vars["SWITCHBOARD_PROJECT"] = s.project.Name
	vars["SWITCHBOARD_CLIENT"] = s.client
	vars["SWITCHBOARD_WORKDIR"] = s.Workdir()
	vars["SWITCHBOARD_HOME"] = s.Home()
	vars["SWITCHBOARD_SAMPLES"] = filepath.Join(s.ProjectDir(), "samples")
	if s.endpoint.name != "" {
		vars["SWITCHBOARD_ENDPOINT"] = s.endpoint.name
	}
	return vars
}

// environ gives vars as KEY=value lines, sorted so the order does not change.
func environ(vars map[string]string) []string {
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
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
// reach the client gets an error at once, so the server does not wait for ever.
func (s *Session) fromChild(m jsonrpc.Message) {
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
	proc := s.proc
	s.mu.Unlock()
	if dropped {
		s.Log().Warn("GET stream closed: the client did not read it and its buffer is full", "limit", streamMaxBytes)
	}
	if !sent && m.Kind() == jsonrpc.Request && proc != nil {
		_ = proc.Send(s.srv.base, jsonrpc.NewError(m.ID, jsonrpc.CodeMethodNotFound, "the client has no open stream for server requests"))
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
