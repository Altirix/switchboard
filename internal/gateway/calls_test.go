package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestClientCancelEndsTheCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	got := make(chan reply, 1)
	go func() {
		r, _ := e.send(context.Background(), http.MethodPost, sid, `{"jsonrpc":"2.0","id":"slow-1","method":"tools/call","params":{"name":"slow"}}`)
		got <- r
	}()
	s := e.session(sid)
	waitFor(t, "the slow call", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.inflight) == 1 })
	if r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow-1"}}`); r.status != http.StatusAccepted {
		t.Fatalf("cancel: %d", r.status)
	}
	var r reply
	select {
	case r = <-got:
	case <-time.After(wait):
		t.Fatal("the cancelled call did not return")
	}
	if len(r.msgs) != 1 || r.msgs[0].Error == nil || !strings.Contains(r.msgs[0].Error.Message, "client cancelled") || string(r.msgs[0].ID) != `"slow-1"` {
		t.Errorf("reply = %d %s", r.status, r.body)
	}
	// The server got the cancellation: it still answers, and nothing waits.
	e.tool(sid, "whoami")
	s.mu.Lock()
	n := len(s.inflight)
	s.mu.Unlock()
	if n != 0 {
		t.Errorf("%d calls in flight, want 0", n)
	}
}

// A call in flight when its session ends gets the code of an ending session, as docs/gateway.md says.
func TestTheEndCancelsACallInFlight(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	got := make(chan reply, 1)
	go func() {
		r, _ := e.send(context.Background(), http.MethodPost, sid, `{"jsonrpc":"2.0","id":"slow-1","method":"tools/call","params":{"name":"slow"}}`)
		got <- r
	}()
	s := e.session(sid)
	waitFor(t, "the slow call", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.inflight) == 1 })
	s.end("owner")
	var r reply
	select {
	case r = <-got:
	case <-time.After(wait):
		t.Fatal("the call did not return")
	}
	if len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != CodeSessionEnding ||
		!strings.Contains(r.msgs[0].Error.Message, "the session is ending: owner") {
		t.Errorf("reply = %d %s", r.status, r.body)
	}
}

func TestCallTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) { k.CallTimeout = Duration(50 * time.Millisecond) })
	})
	sid := e.open()
	e.tool(sid, "whoami")
	m := e.tool(sid, "slow")
	if m.Error == nil || m.Error.Code != CodeCallTimeout || !strings.Contains(m.Error.Message, "50ms") {
		t.Errorf("slow = %+v", m)
	}
}

func TestBindTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.CallTimeout = Duration(time.Nanosecond) }) })
	sid := e.open()
	m := e.tool(sid, "whoami")
	if m.Error == nil || m.Error.Code != CodeServerStart {
		t.Errorf("whoami = %+v", m)
	}
	if e.session(sid).currentState() != StateNew {
		t.Error("a failed bind must leave the session new")
	}
}

func TestBindFailures(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.session(sid)
	// The server cannot start: the project's command is gone.
	e.srv.kinds["p"].Server.Command = []string{"/nonexistent/switchboard-no-such-binary"}
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStart {
		t.Errorf("missing binary: %+v", m)
	}
	// The server answers initialize with an error.
	e.srv.kinds["p"].Server.Command = []string{e.cfg.Kinds["p"].Server.Command[0]}
	e.srv.kinds["p"].Server.Env = map[string]string{testmcp.EnvVar: testmcp.ModeBadInit}
	if m := e.tool(sid, "whoami"); m.Error == nil || !strings.Contains(m.Error.Message, "cannot start") {
		t.Errorf("bad initialize: %+v", m)
	}
	// The client's initialize params cannot be replayed.
	e.srv.kinds["p"].Server.Env = map[string]string{testmcp.EnvVar: testmcp.ModeServe}
	s.init = json.RawMessage(`[]`)
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStart {
		t.Errorf("bad params: %+v", m)
	}
	// The work directory cannot be made.
	s.init = json.RawMessage(`{}`)
	s.srv = mustNew(t, Config{StateDir: "/proc/switchboard-cannot-write"}, Options{})
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStart {
		t.Errorf("no work directory: %+v", m)
	}
	s.srv = e.srv
	if m := e.tool(sid, "whoami"); m.Error != nil {
		t.Errorf("after the fixes: %+v", m)
	}
}

func TestEndDuringBind(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.session(sid)
	proc, err := s.start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	proc.Stop(time.Second)
	// The session ended while its server started: bind stops the new server and refuses.
	s.mu.Lock()
	s.state = StateEnded
	s.mu.Unlock()
	if _, err := s.bind(context.Background()); err == nil {
		t.Error("bind of an ended session must fail")
	}
}

func TestCrashAndRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	if m := e.tool(sid, "exit"); m.Error == nil || m.Error.Code != CodeServerStopped {
		t.Fatalf("exit = %+v", m)
	}
	s := e.session(sid)
	waitFor(t, "the broken state", func() bool { return s.currentState() == StateBroken })
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStopped || !strings.Contains(m.Error.Message, "workspace_restart") {
		t.Fatalf("after the crash = %+v", m)
	}
	if got := text(t, e.tool(sid, "workspace_restart")); !strings.Contains(got, "starts a new one") {
		t.Fatalf("restart = %q", got)
	}
	var w testmcp.Whoami
	if err := json.Unmarshal([]byte(text(t, e.tool(sid, "whoami"))), &w); err != nil || w.Inits != 1 {
		t.Fatalf("after restart: %+v %v", w, err)
	}
	// Restart of a bound session stops its server too.
	if got := text(t, e.tool(sid, "workspace_restart")); !strings.Contains(got, "starts a new one") {
		t.Fatalf("restart = %q", got)
	}
	if s.currentState() != StateNew {
		t.Errorf("state = %s, want new", s.currentState())
	}
}

func TestRestartOfANewSessionFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	var r struct {
		IsError bool `json:"isError"`
	}
	m := e.tool(sid, "workspace_restart")
	if err := json.Unmarshal(m.Result, &r); err != nil || !r.IsError {
		t.Errorf("restart of a new session = %s", m.Result)
	}
}

func TestBadToolsCallParams(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	if m := e.call(sid, "tools/call", `[]`); m.Error == nil || m.Error.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("tools/call [] = %+v", m)
	}
}

func TestWorkspaceStatus(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	var st Status
	if err := json.Unmarshal([]byte(text(t, e.tool(sid, "workspace_status"))), &st); err != nil {
		t.Fatal(err)
	}
	want := Status{
		Session: sid, Project: "p", Kind: "p", Client: "tester", State: StateNew, ProtocolVersion: "2025-06-18",
		Created: e.clock.Now(), LastActive: e.clock.Now(), IdleTimeout: "30m0s",
	}
	if !reflect.DeepEqual(st, want) {
		t.Errorf("status = %+v, want %+v", st, want)
	}
	if e.session(sid).currentState() != StateNew {
		t.Error("workspace_status must not bind")
	}
}

func TestStream(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(_ *Config, o *Options) { o.Heartbeat = 20 * time.Millisecond })
	sid := e.open()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status, header, lines := e.stream(ctx, sid)
	if status != http.StatusOK || header.Get("Content-Type") != "text/event-stream" || header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("GET: %d %v", status, header)
	}
	if got := next(t, lines); got != ": keep-alive" {
		t.Errorf("first line %q, want a keep-alive", got)
	}
	if r := e.do(http.MethodGet, sid, ``, "Accept", "text/event-stream"); r.status != http.StatusConflict {
		t.Errorf("second GET: %d", r.status)
	}
	e.tool(sid, "notify")
	if l := nextData(t, lines); !strings.Contains(l, `"notifications/message"`) {
		t.Errorf("data = %q", l)
	}
	// The server asks the client; the client answers with a POST.
	got := make(chan reply, 1)
	go func() {
		r, _ := e.send(context.Background(), http.MethodPost, sid, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"ask"}}`)
		got <- r
	}()
	var ask jsonrpc.Message
	if err := json.Unmarshal([]byte(nextData(t, lines)), &ask); err != nil {
		t.Fatal(err)
	}
	if ask.Method != "roots/list" || ask.Kind() != jsonrpc.Request {
		t.Fatalf("server request = %+v", ask)
	}
	if r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":`+string(ask.ID)+`,"result":{"roots":[]}}`); r.status != http.StatusAccepted {
		t.Fatalf("answer: %d", r.status)
	}
	r := <-got
	if len(r.msgs) != 1 || !strings.Contains(text(t, r.msgs[0]), `"roots":[]`) {
		t.Errorf("ask = %s", r.body)
	}
	// Ending the session ends the stream.
	e.srv.Shutdown()
	for range lines {
	}
}

func TestServerRequestWithoutStreamGetsAnError(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	if got := text(t, e.tool(sid, "ask")); !strings.Contains(got, "no open stream") {
		t.Errorf("ask = %q", got)
	}
}

func TestStreamOfAnEndingSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.session(sid)
	s.mu.Lock()
	s.state = StateEnding
	s.mu.Unlock()
	if r := e.do(http.MethodGet, sid, ``, "Accept", "text/event-stream"); r.status != http.StatusNotFound {
		t.Errorf("GET: %d", r.status)
	}
	s.mu.Lock()
	s.state = StateNew
	s.mu.Unlock()
}

func TestStreamEndsWhenTheClientLeaves(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	ctx, cancel := context.WithCancel(context.Background())
	status, _, lines := e.stream(ctx, sid)
	if status != http.StatusOK {
		t.Fatal(status)
	}
	s := e.session(sid)
	waitFor(t, "the stream", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.stream != nil })
	cancel()
	for range lines {
	}
	waitFor(t, "the stream to close", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.stream == nil })
}

func TestLogWriterAndTruncate(t *testing.T) {
	t.Parallel()
	w := &logWriter{log: mustNew(t, Config{}, Options{}).opt.Log, session: "s"}
	if n, err := w.Write([]byte("a\nb\n")); n != 4 || err != nil {
		t.Errorf("Write = %d, %v", n, err)
	}
	if got := truncate([]byte(strings.Repeat("x", 1001))); len(got) != 1003 || !strings.HasSuffix(got, "...") {
		t.Errorf("truncate gives %d bytes", len(got))
	}
	if got := truncate([]byte("short")); got != "short" {
		t.Errorf("truncate = %q", got)
	}
}

func TestNewSessionID(t *testing.T) {
	t.Parallel()
	a, b := newSessionID(), newSessionID()
	if a == b || len(a) < 26 {
		t.Errorf("ids %q and %q", a, b)
	}
	for _, r := range a {
		if r < 0x21 || r > 0x7e {
			t.Errorf("id %q has a character that is not visible ASCII", a)
		}
	}
}

// The codes are part of the documented contract (docs/gateway.md, section 6).
func TestErrorCodes(t *testing.T) {
	t.Parallel()
	got := []int{CodeSessionEnding, CodeServerStopped, CodeServerStart, CodeCallTimeout, CodeSessionLimit, CodeNoMemory, CodeDraining}
	want := []int{-32001, -32002, -32003, -32004, -32005, -32006, -32007}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("code %d = %d, want %d", i, got[i], want[i])
		}
	}
}

func TestTruncateAtTheLimit(t *testing.T) {
	t.Parallel()
	b := []byte(strings.Repeat("x", 1000))
	if got := truncate(b); got != string(b) {
		t.Errorf("a line of exactly 1000 bytes must stay whole, got %d bytes", len(got))
	}
}

func TestInstructionsPassThrough(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := e.do(http.MethodPost, "", initBody)
	if strings.Contains(string(r.msgs[0].Result), "instructions") {
		t.Errorf("no instructions from the server must give none: %s", r.msgs[0].Result)
	}
	e.srv.kinds["p"].probe.Instructions = "Use the tools."
	r = e.do(http.MethodPost, "", initBody)
	if !strings.Contains(string(r.msgs[0].Result), `"instructions":"Use the tools."`) {
		t.Errorf("result = %s", r.msgs[0].Result)
	}
}

func TestIdleAtExactlyTheTimeoutStays(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.clock.Add(30 * time.Minute)
	e.srv.Reap()
	if e.session(sid) == nil {
		t.Fatal("a session idle for exactly the timeout must stay")
	}
	e.clock.Add(time.Nanosecond)
	e.srv.Reap()
	if e.session(sid) != nil {
		t.Fatal("a session idle for longer must end")
	}
}

func TestOldServerExitDoesNotBreakTheSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.session(sid)
	old, err := s.start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	old.Stop(time.Second)
	e.tool(sid, "whoami") // binds a new server
	s.watch(old)          // the old server's exit arrives late
	if s.currentState() != StateBound {
		t.Errorf("state = %s, want bound", s.currentState())
	}
}

func TestEndRunsOnce(t *testing.T) {
	t.Parallel()
	var log lockedLog
	e := newEnv(t, func(_ *Config, o *Options) { o.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	sid := e.open()
	s := e.session(sid)
	s.end("first")
	s.end("second")
	if n := strings.Count(log.String(), "session end"); n != 1 {
		t.Errorf("%d end entries, want 1:\n%s", n, log.String())
	}
}
