package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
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
	srv      *Server
	project  *project
	id       string
	client   string
	version  string
	init     json.RawMessage
	created  time.Time
	bindLock sync.Mutex

	mu         sync.Mutex
	state      State
	workdir    string
	prepared   bool
	values     map[string]any
	proc       *child.Process
	lastActive time.Time
	running    int
	inflight   map[string]context.CancelCauseFunc
	stream     chan []byte
	calls      []Call
}

func newSession(srv *Server, p *project, id, client, version string, init json.RawMessage) *Session {
	now := srv.opt.Now()
	return &Session{
		srv: srv, project: p, id: id, client: client, version: version, init: init, created: now,
		state: StateNew, lastActive: now, inflight: map[string]context.CancelCauseFunc{}, values: map[string]any{},
	}
}

func (s *Session) dir() string {
	return filepath.Join(s.project.dir(s.srv.cfg.StateDir), "sessions", s.id)
}

func (s *Session) grace() time.Duration { return time.Duration(s.project.kind.StopGrace) }

// ID is the session id.
func (s *Session) ID() string { return s.id }

// Client is the client's name, from clientInfo.
func (s *Session) Client() string { return s.client }

// Project is the session's project.
func (s *Session) Project() Project { return s.project.Project }

// ProjectDir is the project's folder in the state folder.
func (s *Session) ProjectDir() string { return s.project.dir(s.srv.cfg.StateDir) }

// Dir is the session's folder. It holds work and home.
func (s *Session) Dir() string { return s.dir() }

// Home is the session's home folder, for the {home} template.
func (s *Session) Home() string { return filepath.Join(s.dir(), "home") }

// Workdir is the server's working directory, for the {workspace} template.
func (s *Session) Workdir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workdir == "" {
		return filepath.Join(s.dir(), "work")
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key]
}

// SetValue keeps a capability's value for this session.
func (s *Session) SetValue(key string, v any) {
	s.mu.Lock()
	s.values[key] = v
	s.mu.Unlock()
}

// State is the session's state.
func (s *Session) State() State { return s.currentState() }

// Parked reports whether the session ended parked. A Releaser reads it: Release runs before the state is final.
func (s *Session) Parked() bool {
	s.srv.mu.Lock()
	defer s.srv.mu.Unlock()
	_, ok := s.srv.parked[s.id]
	return ok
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

func (s *Session) begin() {
	s.mu.Lock()
	s.running++
	s.lastActive = s.srv.opt.Now()
	s.mu.Unlock()
}

func (s *Session) finish() {
	s.mu.Lock()
	s.running--
	s.lastActive = s.srv.opt.Now()
	s.mu.Unlock()
}

// leaving reports whether the session has started its end path, or finished it. A session that ended stays in the
// server's list until its end path takes the server's lock to remove it.
func (s *Session) leaving() bool {
	st := s.currentState()
	return st == StateEnding || st == StateEnded || st == StateParked
}

func (s *Session) currentState() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// handleAll handles the messages of one POST in order and returns the responses to its requests.
func (s *Session) handleAll(ctx context.Context, msgs []jsonrpc.Message) []jsonrpc.Message {
	s.begin()
	defer s.finish()
	var replies []jsonrpc.Message
	for _, m := range msgs {
		switch m.Kind() {
		case jsonrpc.Request:
			replies = append(replies, s.request(ctx, m))
		case jsonrpc.Notification:
			s.notification(m)
		case jsonrpc.Response:
			s.toChild(m)
		default:
			replies = append(replies, jsonrpc.NewError(nil, jsonrpc.CodeInvalidRequest, "not a valid JSON-RPC 2.0 message"))
		}
	}
	return replies
}

func (s *Session) request(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	if s.leaving() {
		return jsonrpc.NewError(m.ID, CodeSessionEnding, "the session is ending; initialize a new one")
	}
	switch m.Method {
	case "ping":
		return result(m.ID, map[string]any{})
	case "initialize":
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidRequest, "the session is already initialized")
	case "tools/list":
		return s.toolsList(ctx, m)
	case "tools/call":
		start := s.srv.opt.Now()
		reply := s.call(ctx, m)
		s.recordCall(callOf(m, reply, start, s.srv.opt.Now()))
		return reply
	}
	return s.forward(ctx, m)
}

func (s *Session) call(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	if reply, ok := s.injectedCall(ctx, m); ok {
		return reply
	}
	if err := s.checkCall(ctx, m); err != nil {
		return textResult(m.ID, err.Error(), true)
	}
	return s.forward(ctx, m)
}

// callOf describes a tools/call and its reply for the portal, without the arguments.
func callOf(m, reply jsonrpc.Message, start, end time.Time) Call {
	var p struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(m.Params, &p)
	c := Call{Time: start.UTC(), Tool: p.Name, Duration: end.Sub(start), Size: len(reply.Result), Result: "ok"}
	if reply.Error != nil {
		c.Result, c.Detail = "failed", reply.Error.Message
		return c
	}
	var r struct {
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(reply.Result, &r) == nil && r.IsError {
		c.Result = "error"
	}
	return c
}

func (s *Session) notification(m jsonrpc.Message) {
	switch m.Method {
	case "notifications/initialized":
		// The gateway sends its own to the server when it binds.
		return
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return
		}
		s.mu.Lock()
		cancel := s.inflight[jsonrpc.IDKey(p.RequestID)]
		s.mu.Unlock()
		if cancel != nil {
			cancel(errClientCancelled)
		}
		return
	}
	s.toChild(m)
}

// toChild passes a message to the server when there is one, and drops it when there is none.
func (s *Session) toChild(m jsonrpc.Message) {
	s.mu.Lock()
	proc := s.proc
	s.mu.Unlock()
	if proc != nil {
		_ = proc.Send(m)
	}
}

// forward sends a request to the server, binding the session first when needed, and gives the response the
// client's id.
func (s *Session) forward(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	ctx, stop := context.WithTimeout(ctx, time.Duration(s.project.kind.CallTimeout))
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	proc, err := s.bind(ctx)
	if err != nil {
		var re *jsonrpc.Error
		if errors.As(err, &re) {
			return jsonrpc.NewError(m.ID, re.Code, re.Message)
		}
		return jsonrpc.NewError(m.ID, CodeServerStart, "the server did not start: "+err.Error())
	}
	childID, ch, err := proc.Begin(m.Method, m.Params)
	if err != nil {
		return stopped(m.ID)
	}
	key := jsonrpc.IDKey(m.ID)
	s.mu.Lock()
	s.inflight[key] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
	}()
	select {
	case resp, ok := <-ch:
		if !ok {
			return stopped(m.ID)
		}
		resp.ID = m.ID
		return resp
	case <-ctx.Done():
		cause := context.Cause(ctx)
		_ = proc.Abandon(childID, cause.Error())
		if errors.Is(cause, context.DeadlineExceeded) {
			return jsonrpc.NewError(m.ID, CodeCallTimeout, fmt.Sprintf("the call took longer than %s and was cancelled", time.Duration(s.project.kind.CallTimeout)))
		}
		if errors.Is(cause, errEnding) {
			return jsonrpc.NewError(m.ID, CodeSessionEnding, "the call was cancelled: "+cause.Error()+"; initialize a new one")
		}
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInternalError, "the call was cancelled: "+cause.Error())
	}
}

func stopped(id json.RawMessage) jsonrpc.Message {
	return jsonrpc.NewError(id, CodeServerStopped, "the server process stopped; call workspace_restart to start a new one")
}

func result(id json.RawMessage, v any) jsonrpc.Message {
	m, err := jsonrpc.NewResult(id, v)
	if err != nil {
		return jsonrpc.NewError(id, jsonrpc.CodeInternalError, err.Error())
	}
	return m
}

// bind gives the session's server process, and starts it when the session is new (docs/design.md, section 5.1,
// step 4).
func (s *Session) bind(ctx context.Context) (*child.Process, error) {
	s.bindLock.Lock()
	defer s.bindLock.Unlock()
	s.mu.Lock()
	st, proc := s.state, s.proc
	s.mu.Unlock()
	switch st {
	case StateBound:
		return proc, nil
	case StateBroken:
		return nil, &jsonrpc.Error{Code: CodeServerStopped, Message: "the server process stopped; call workspace_restart to start a new one"}
	case StateNew:
	default:
		return nil, &jsonrpc.Error{Code: CodeSessionEnding, Message: "the session is ending; initialize a new one"}
	}
	proc, err := s.start(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.state != StateNew {
		s.mu.Unlock()
		proc.Stop(s.grace())
		return nil, &jsonrpc.Error{Code: CodeSessionEnding, Message: "the session is ending; initialize a new one"}
	}
	s.state, s.proc = StateBound, proc
	s.mu.Unlock()
	go s.watch(proc)
	s.srv.opt.Log.Info("session bind", "session", s.id, "project", s.project.Name)
	return proc, nil
}

// prepare makes the session's folders and runs the capabilities' Prepare hooks, once for the session.
func (s *Session) prepare(ctx context.Context) error {
	s.mu.Lock()
	done := s.prepared
	s.mu.Unlock()
	if done {
		return nil
	}
	for _, d := range []string{s.dir(), filepath.Join(s.dir(), "work"), s.Home()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("session directory: %w", err)
		}
	}
	for _, c := range s.project.kind.caps {
		if p, ok := c.(Preparer); ok {
			if err := p.Prepare(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", c.Name(), err)
			}
		}
	}
	s.mu.Lock()
	s.prepared = true
	rec := sessionRecord{ID: s.id, Project: s.project.Name, Client: s.client, Version: s.version, Created: s.created.UTC(), Workdir: s.workdir}
	s.mu.Unlock()
	return writeRecord(filepath.Join(s.dir(), recordFile), rec)
}

// start runs the server process in the session's work directory and replays the client's initialize to it.
func (s *Session) start(ctx context.Context) (*child.Process, error) {
	if err := s.prepare(ctx); err != nil {
		return nil, err
	}
	expand := s.expander()
	cmd := s.project.kind.Server.Command
	args := make([]string, 0, len(cmd))
	for _, a := range cmd[1:] {
		args = append(args, expand(a))
	}
	proc, err := child.Start(child.Spec{
		Path:      cmd[0],
		Args:      args,
		Dir:       s.Workdir(),
		Env:       s.env(expand),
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
		err = proc.Send(jsonrpc.NewNotification("notifications/initialized", nil))
	}
	if err != nil {
		proc.Stop(s.grace())
		return nil, fmt.Errorf("initialize: %w", err)
	}
	return proc, nil
}

// replayParams are the client's initialize params with the version that the gateway agreed with the client.
func replayParams(init json.RawMessage, version string) (json.RawMessage, error) {
	var p map[string]json.RawMessage
	if err := json.Unmarshal(init, &p); err != nil {
		return nil, fmt.Errorf("client params: %w", err)
	}
	v, err := json.Marshal(version)
	if err != nil {
		return nil, fmt.Errorf("client params: %w", err)
	}
	p["protocolVersion"] = v
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("client params: %w", err)
	}
	return b, nil
}

// expander replaces the templates {session}, {project}, {workspace} and {home} (docs/design.md, section 3,
// rule 3).
func (s *Session) expander() func(string) string {
	r := strings.NewReplacer("{session}", s.id, "{project}", s.project.Name, "{workspace}", s.Workdir(), "{home}", s.Home())
	return r.Replace
}

// env is the kind's environment, with templates replaced, and the session's variables, sorted so the order does not
// change.
func (s *Session) env(expand func(string) string) []string {
	vars := map[string]string{}
	for k, v := range s.project.kind.Server.Env {
		vars[k] = expand(v)
	}
	vars["SWITCHBOARD_SESSION"] = s.id
	vars["SWITCHBOARD_PROJECT"] = s.project.Name
	vars["SWITCHBOARD_CLIENT"] = s.client
	vars["SWITCHBOARD_WORKDIR"] = s.Workdir()
	vars["SWITCHBOARD_HOME"] = s.Home()
	vars["SWITCHBOARD_SAMPLES"] = filepath.Join(s.ProjectDir(), "samples")
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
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
	sent := false
	if s.stream != nil {
		select {
		case s.stream <- b:
			sent = true
		default:
		}
	}
	proc := s.proc
	s.mu.Unlock()
	if !sent && m.Kind() == jsonrpc.Request && proc != nil {
		_ = proc.Send(jsonrpc.NewError(m.ID, jsonrpc.CodeMethodNotFound, "the client has no open stream for server requests"))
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
	s.srv.opt.Log.Info("session restart", "session", s.id)
	return nil
}

// endTimeout bounds the capabilities' end steps, such as a WIP commit and push.
const endTimeout = 10 * time.Minute

// end runs the end path (docs/design.md, section 5.5): stop the server, run the capabilities' end steps, then
// delete the session's directory. When an end step fails, the session is parked and its directory stays.
func (s *Session) end(reason string) {
	if proc, stream, ok := s.startEnd(reason); ok {
		s.finishEnd(reason, proc, stream)
	}
}

// startEnd marks the session as ending and takes its process. It reports false when the session already ends.
func (s *Session) startEnd(reason string) (*child.Process, chan []byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StateEnding || s.state == StateEnded {
		return nil, nil, false
	}
	s.state = StateEnding
	proc, stream := s.proc, s.stream
	s.proc, s.stream = nil, nil
	for _, cancel := range s.inflight {
		cancel(fmt.Errorf("%w: %s", errEnding, reason))
	}
	return proc, stream, true
}

// finishEnd stops the process and runs the rest of the end path.
func (s *Session) finishEnd(reason string, proc *child.Process, stream chan []byte) {
	if stream != nil {
		close(stream)
	}
	if proc != nil {
		proc.Stop(s.grace())
	}
	final := StateEnded
	if err := s.runEnders(reason); err != nil {
		final = StateParked
		s.Log().Error("session parked: an end step failed; the directory stays", "reason", reason, "error", err.Error())
		s.srv.park(s, reason, err)
	} else if err := os.RemoveAll(s.dir()); err != nil {
		s.Log().Error("cannot remove the session directory", "error", err.Error())
	}
	s.release()
	s.mu.Lock()
	s.state = final
	s.mu.Unlock()
	s.srv.remove(s.id)
	s.Emit(Event{Type: EventSessionEnd, Detail: string(final) + ": " + reason})
	entry := AuditEntry{Actor: s.client, Project: s.project.Name, Session: s.id, Action: "session.end", Detail: reason}
	if final == StateParked {
		entry.Result = "parked"
	}
	s.srv.Audit(entry)
	s.srv.opt.Log.Info("session end", "session", s.id, "project", s.project.Name, "reason", reason, "state", string(final))
}

// release runs the Release hooks.
func (s *Session) release() {
	for _, c := range s.project.kind.caps {
		if r, ok := c.(Releaser); ok {
			r.Release(s)
		}
	}
}

// runEnders runs the end steps. They do not use the context of the request that ended the session: a client that
// goes away must not stop a WIP commit and push.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached end path; nolintlint sees no issue here.
func (s *Session) runEnders(reason string) error {
	s.mu.Lock()
	prepared := s.prepared
	s.mu.Unlock()
	if !prepared {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.srv.base, endTimeout)
	defer cancel()
	var errs []error
	for _, c := range s.project.kind.caps {
		if e, ok := c.(Ender); ok {
			if err := e.End(ctx, s, reason); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", c.Name(), err))
			}
		}
	}
	return errors.Join(errs...)
}
