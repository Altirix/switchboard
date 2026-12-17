package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/runner"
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
	id      string
	client  string
	// named is true when the edge named the client with X-MCP-Client. Only such a name counts for maxSessionsPerClient.
	named    bool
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
}

func newSession(srv *Server, p *project, id, client, version string, init json.RawMessage) *Session {
	now := srv.opt.Now()
	return &Session{
		srv: srv, project: p, id: id, client: bounded(client, maxClient), version: version, init: init, created: now,
		state: StateNew, lastActive: now, inflight: map[string]context.CancelCauseFunc{}, values: map[string]any{},
	}
}

func (s *Session) grace() time.Duration { return time.Duration(s.project.kind.StopGrace) }

// ID is the session id.
func (s *Session) ID() string { return s.id }

// Client is the client's name, made safe by bounded: from the edge's X-MCP-Client header, else from clientInfo.
func (s *Session) Client() string { return s.client }

// actor is the session's actor in the audit. The prefix keeps an agent's chosen name apart from an SSO user.
func (s *Session) actor() string { return "client:" + s.client }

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

// maxReplyBytes bounds the replies of one POST. A batch of small requests must not make a reply of any size.
const maxReplyBytes = 16 << 20

// errReplyFull answers the requests of a POST after its replies reach maxReplyBytes. They do not run.
var errReplyFull = &jsonrpc.Error{Code: CodeReplyTooLarge, Message: "the replies of this POST are over 16 MiB, so this request did not run; send it in a new POST"}

// handleAll handles the messages of one POST in order and returns the responses to its requests. When the replies
// reach maxReplyBytes, the requests that follow get errReplyFull and do not run.
func (s *Session) handleAll(ctx context.Context, msgs []jsonrpc.Message) []jsonrpc.Message {
	s.active(1)
	defer s.active(-1)
	var replies []jsonrpc.Message
	size := 0
	for _, m := range msgs {
		switch m.Kind() {
		case jsonrpc.Request:
			if size > maxReplyBytes {
				replies = append(replies, replyError(m.ID, errReplyFull))
				continue
			}
			r := s.request(ctx, m)
			size += replySize(r)
			replies = append(replies, r)
		case jsonrpc.Notification:
			s.notification(ctx, m)
		case jsonrpc.Response:
			s.toChild(ctx, m)
		default:
			replies = append(replies, jsonrpc.NewError(nil, jsonrpc.CodeInvalidRequest, "not a valid JSON-RPC 2.0 message"))
		}
	}
	return replies
}

// replySize is about the encoded size of a reply. It counts the parts that can be large.
func replySize(m jsonrpc.Message) int {
	n := len(m.ID) + len(m.Result)
	if m.Error != nil {
		n += len(m.Error.Message) + len(m.Error.Data)
	}
	return n
}

func (s *Session) request(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	if s.leaving() {
		return replyError(m.ID, errGone)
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
		return s.withNotices(reply)
	}
	return s.forward(ctx, m)
}

// callOf describes a tools/call and its reply for the portal, without the arguments.
func callOf(m, reply jsonrpc.Message, start, end time.Time) Call {
	var p struct {
		Name string `json:"name"`
	}
	p.Name, _, _ = callParams(m.Params)
	c := Call{Time: start.UTC(), Tool: bounded(p.Name, maxTool), Duration: end.Sub(start), Size: len(reply.Result), Result: "ok"}
	if reply.Error != nil {
		c.Result, c.Detail = "failed", bounded(reply.Error.Message, maxDetail)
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

func (s *Session) notification(ctx context.Context, m jsonrpc.Message) {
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
		if cancel := locked(&s.mu, func() context.CancelCauseFunc { return s.inflight[jsonrpc.IDKey(p.RequestID)] }); cancel != nil {
			cancel(errClientCancelled)
		}
		return
	}
	s.toChild(ctx, m)
}

// toChild passes a message to the server when there is one, and drops it when there is none.
func (s *Session) toChild(ctx context.Context, m jsonrpc.Message) {
	if proc := locked(&s.mu, func() *child.Process { return s.proc }); proc != nil {
		_ = proc.Send(ctx, m)
	}
}

// forward sends a request to the server, binding the session first when needed, and gives the response the
// client's id.
func (s *Session) forward(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	ctx, stop := context.WithTimeout(ctx, time.Duration(s.project.kind.CallTimeout))
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// The id is the key of notifications/cancelled. Two calls with one id would share it. The call is in inflight
	// before it binds, so an end that starts at any later moment cancels it: it never reaches a stopping server.
	key := jsonrpc.IDKey(m.ID)
	s.mu.Lock()
	if _, dup := s.inflight[key]; dup {
		s.mu.Unlock()
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidRequest, "a request with this id is already running in this session")
	}
	s.inflight[key] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
	}()
	proc, err := s.bind(ctx)
	if err != nil {
		if re, ok := errors.AsType[*jsonrpc.Error](err); ok {
			return replyError(m.ID, re)
		}
		return jsonrpc.NewError(m.ID, CodeServerStart, "the server did not start: "+err.Error())
	}
	childID, ch, err := proc.Begin(ctx, m.Method, m.Params)
	if err != nil {
		if ctx.Err() != nil {
			return s.cancelled(ctx, m.ID)
		}
		return replyError(m.ID, errStopped)
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return replyError(m.ID, errStopped)
		}
		resp.ID = m.ID
		return resp
	case <-ctx.Done():
		_ = proc.Abandon(ctx, childID, context.Cause(ctx).Error())
		return s.cancelled(ctx, m.ID)
	}
}

// cancelled is the reply to a call whose context ended.
func (s *Session) cancelled(ctx context.Context, id json.RawMessage) jsonrpc.Message {
	cause := context.Cause(ctx)
	if errors.Is(cause, context.DeadlineExceeded) {
		return jsonrpc.NewError(id, CodeCallTimeout, fmt.Sprintf("the call took longer than %s and was cancelled", time.Duration(s.project.kind.CallTimeout)))
	}
	if errors.Is(cause, errEnding) {
		return jsonrpc.NewError(id, CodeSessionEnding, "the call was cancelled: "+cause.Error()+"; initialize a new one")
	}
	return jsonrpc.NewError(id, jsonrpc.CodeInternalError, "the call was cancelled: "+cause.Error())
}

// The errors of a session that cannot take a call.
var (
	errStopped = &jsonrpc.Error{Code: CodeServerStopped, Message: "the server process stopped; call workspace_restart to start a new one"}
	errGone    = &jsonrpc.Error{Code: CodeSessionEnding, Message: "the session is ending; initialize a new one"}
)

func replyError(id json.RawMessage, e *jsonrpc.Error) jsonrpc.Message {
	return jsonrpc.NewError(id, e.Code, e.Message)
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
		return nil, errStopped
	case StateNew:
	default:
		return nil, errGone
	}
	// The end path cancels the start through binding, so a server that hangs in initialize stops with the session.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	s.mu.Lock()
	if s.state != StateNew {
		s.mu.Unlock()
		return nil, errGone
	}
	s.binding = cancel
	s.mu.Unlock()
	proc, err := s.start(ctx)
	s.mu.Lock()
	s.binding = nil
	if err == nil && s.state != StateNew {
		s.mu.Unlock()
		proc.Stop(s.grace())
		return nil, errGone
	}
	if err != nil {
		left := s.state != StateNew
		s.mu.Unlock()
		if left {
			return nil, errGone
		}
		return nil, err
	}
	s.state, s.proc = StateBound, proc
	s.mu.Unlock()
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
	rec := sessionRecord{ID: s.id, Project: s.project.Name, Client: s.client, Version: s.version, Created: s.created.UTC(), Workdir: s.workdir}
	s.mu.Unlock()
	return writeJSONFile(filepath.Join(s.PrivateDir(), recordFile), rec)
}

// start runs the server process in the session's work directory and replays the client's initialize to it.
func (s *Session) start(ctx context.Context) (*child.Process, error) {
	if err := s.prepare(ctx); err != nil {
		return nil, err
	}
	expand := templates(s.id, s.project.Name, s.Workdir(), s.Home(), s.project.kind.sockets(SocketDir(s.srv.cfg.StateDir, s.id)))
	if err := s.startSidecars(ctx, expand); err != nil {
		return nil, err
	}
	req := runner.Request{Kind: s.project.Kind, Project: s.project.Name, Session: s.id, Locked: s.locked(ctx)}
	proc, err := s.srv.startServer(ctx, req, child.Spec{
		Path:      s.project.kind.Server.Command[0],
		Args:      s.project.kind.args(expand),
		Dir:       s.Workdir(),
		Env:       s.env(expand),
		Stderr:    &logWriter{log: s.srv.opt.Log, session: s.id},
		OnMessage: s.fromChild,
		OnBadLine: func(line []byte) {
			s.srv.opt.Log.Warn("server wrote a line that is not JSON-RPC", "session", s.id, "line", truncate(line))
		},
	}, s.grace())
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

// startServer starts a server as a child process, or through the runner when the config has one. req names the
// kind and the session, or the probe; startServer adds the command, env, folder and grace of spec.
func (s *Server) startServer(ctx context.Context, req runner.Request, spec child.Spec, grace time.Duration) (*child.Process, error) {
	if s.cfg.Runner == nil {
		return child.Start(spec)
	}
	req.Command = append([]string{spec.Path}, spec.Args...)
	req.Env, req.Dir, req.Grace = spec.Env, spec.Dir, grace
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

// args are the server's arguments, with the templates replaced.
func (k *kindState) args(expand func(string) string) []string {
	args := make([]string, 0, len(k.Server.Command))
	for _, a := range k.Server.Command[1:] {
		args = append(args, expand(a))
	}
	return args
}

// env is the kind's environment, with templates replaced, and the session's variables, sorted so the order does not
// change.
func (s *Session) env(expand func(string) string) []string {
	vars := map[string]string{}
	for k, v := range s.project.kind.Server.Env {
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
	if s.state == StateEnding || s.state == StateEnded || s.state == StateParked {
		return nil, nil, false
	}
	s.state = StateEnding
	proc, stream := s.proc, s.stream
	s.proc, s.stream, s.streamBytes = nil, nil, 0
	cause := fmt.Errorf("%w: %s", errEnding, reason)
	for _, cancel := range s.inflight {
		cancel(cause)
	}
	if s.binding != nil {
		s.binding(cause)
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
	// Wait for a bind that runs: it stops the process that it started, so no server outlives the session.
	s.bindLock.Lock()
	s.bindLock.Unlock() //nolint:staticcheck // SA2001: the lock is a wait for bind, not a guard.
	// The sidecars stop before the end steps, so the files that they write are complete in the WIP commit.
	s.stopSidecars()
	final := StateEnded
	if err := s.runEnders(reason); err != nil {
		final = StateParked
		s.Log().Error("session parked: an end step failed; the directory stays", "reason", reason, "error", err.Error())
		s.srv.park(s, reason, err)
	} else if err := removeSessionDirs(s.ProjectDir(), s.id); err != nil {
		s.Log().Error("cannot remove the session directory", "error", err.Error())
	}
	s.release()
	s.mu.Lock()
	s.state = final
	s.mu.Unlock()
	s.srv.remove(s.id)
	s.Emit(Event{Type: EventSessionEnd, Detail: string(final) + ": " + reason})
	entry := AuditEntry{Actor: s.actor(), Project: s.project.Name, Session: s.id, Action: "session.end", Detail: reason}
	if final == StateParked {
		entry.Result = "parked"
	}
	s.srv.Audit(entry)
	s.srv.opt.Log.Info("session end", "session", s.id, "project", s.project.Name, "reason", reason, "state", string(final))
}

// release runs the Release hooks.
func (s *Session) release() {
	for _, r := range hooks[Releaser](s.project.kind.caps) {
		r.Release(s)
	}
}

// runEnders runs the end steps. They do not use the context of the request that ended the session: a client that
// goes away must not stop a WIP commit and push.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached end path; nolintlint sees no issue here.
func (s *Session) runEnders(reason string) error {
	if !locked(&s.mu, func() bool { return s.prepared }) {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.srv.base, endTimeout)
	defer cancel()
	var errs []error
	for name, e := range hooks[Ender](s.project.kind.caps) {
		if err := e.End(ctx, s, reason); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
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
