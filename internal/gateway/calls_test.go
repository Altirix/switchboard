package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestClientCancelEndsTheCall(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	got := e.slowCall(t, sid)
	if r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow-1"}}`); r.status != http.StatusAccepted {
		t.Fatalf("cancel: %d", r.status)
	}
	r := receive(t, got)
	if len(r.msgs) != 1 || r.msgs[0].Error == nil || !strings.Contains(r.msgs[0].Error.Message, "client cancelled") || string(r.msgs[0].ID) != `"slow-1"` {
		t.Errorf("reply = %d %s", r.status, r.body)
	}
	// The server got the cancellation: it still answers, and nothing waits.
	e.tool(sid, "whoami")
	if n := inflight(e.srv.session(sid)); n != 0 {
		t.Errorf("%d calls in flight, want 0", n)
	}
}

// A call in flight when its session ends gets the code of an ending session, as docs/gateway.md says.
func TestTheEndCancelsACallInFlight(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	got := e.slowCall(t, sid)
	e.srv.session(sid).end("owner")
	r := receive(t, got)
	if len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != CodeSessionEnding ||
		!strings.Contains(r.msgs[0].Error.Message, "the session is ending: owner") {
		t.Errorf("reply = %d %s", r.status, r.body)
	}
}

// The timeout also bounds the bind of the first call, which starts the child. A busy machine can take more than
// 100 ms to start a test binary with the race detector, so the timeout has room for that.
func TestCallTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) { k.CallTimeout = conf.Duration(time.Second) })
	})
	sid := e.open()
	if m := e.tool(sid, "whoami"); m.Error != nil {
		t.Fatalf("the first call, which starts the child: %+v", m)
	}

	m := e.tool(sid, "slow")

	if m.Error == nil || m.Error.Code != CodeCallTimeout || !strings.Contains(m.Error.Message, "1s") {
		t.Errorf("slow = %+v", m)
	}
}

func TestBindTimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) { k.CallTimeout = conf.Duration(time.Nanosecond) })
	})
	sid := e.open()
	m := e.tool(sid, "whoami")
	if m.Error == nil || m.Error.Code != CodeServerStart {
		t.Errorf("whoami = %+v", m)
	}
	if e.srv.session(sid).State() != StateNew {
		t.Error("a failed bind must leave the session new")
	}
}

func TestBindFailures(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.srv.session(sid)
	// The server cannot start: the project's command is gone.
	e.srv.kinds["p"].main().server.Command = []string{"/nonexistent/switchboard-no-such-binary"}
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStart {
		t.Errorf("missing binary: %+v", m)
	}
	// The server answers initialize with an error.
	e.srv.kinds["p"].main().server.Command = []string{e.cfg.Kinds["p"].Server.Command[0]}
	e.srv.kinds["p"].main().server.Env = map[string]string{testmcp.EnvVar: testmcp.ModeBadInit}
	if m := e.tool(sid, "whoami"); m.Error == nil || !strings.Contains(m.Error.Message, "cannot start") {
		t.Errorf("bad initialize: %+v", m)
	}
	// The client's initialize params cannot be replayed.
	e.srv.kinds["p"].main().server.Env = map[string]string{testmcp.EnvVar: testmcp.ModeServe}
	s.init = json.RawMessage(`[]`)
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStart {
		t.Errorf("bad params: %+v", m)
	}
	// The work directory cannot be made.
	s.init = json.RawMessage(`{}`)
	s.srv = mustNew(t, Config{StateDir: "/proc/switchboard-cannot-write"}, Options{State: e.srv.State()})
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
	s := e.srv.session(sid)
	proc, err := s.start(context.Background())
	must(t, err)
	proc.Stop(time.Second)
	// The session ended while its server started: bind stops the new server and refuses.
	setState(s, StateEnded)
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
	s := e.srv.session(sid)
	waitFor(t, "the broken state", func() bool { return s.State() == StateBroken })
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStopped || !strings.Contains(m.Error.Message, "workspace_restart") {
		t.Fatalf("after the crash = %+v", m)
	}
	if got := text(t, e.tool(sid, "workspace_restart")); !strings.Contains(got, "starts a new one") {
		t.Fatalf("restart = %q", got)
	}
	if w := decode[testmcp.Whoami](t, e.tool(sid, "whoami")); w.Inits != 1 {
		t.Fatalf("after restart: %+v", w)
	}
	// Restart of a bound session stops its server too.
	if got := text(t, e.tool(sid, "workspace_restart")); !strings.Contains(got, "starts a new one") {
		t.Fatalf("restart = %q", got)
	}
	if s.State() != StateNew {
		t.Errorf("state = %s, want new", s.State())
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
	st := decode[Status](t, e.tool(sid, "workspace_status"))
	want := Status{
		Session: sid, Project: "p", Kind: "p", Client: "tester", State: StateNew, ProtocolVersion: "2025-06-18",
		Created: e.clock.Now(), LastActive: e.clock.Now(), IdleTimeout: "30m0s",
	}
	if !reflect.DeepEqual(st, want) {
		t.Errorf("status = %+v, want %+v", st, want)
	}
	if e.srv.session(sid).State() != StateNew {
		t.Error("workspace_status must not bind")
	}
}

func TestStream(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(_ *Config, o *Options) { o.Heartbeat = 100 * time.Millisecond })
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
	got := e.sendAsync(sid, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"ask"}}`)
	var ask jsonrpc.Message
	must(t, json.Unmarshal([]byte(nextData(t, lines)), &ask))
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
	s := e.srv.session(sid)
	// e.stream gives the status at once, so a GET that wrongly opens a stream fails and does not hang.
	for _, st := range []State{StateEnding, StateEnded, StateParked} {
		setState(s, st)
		ctx, cancel := context.WithCancel(context.Background())
		if status, _, _ := e.stream(ctx, sid); status != http.StatusNotFound {
			t.Errorf("GET of a session that is %s: %d", st, status)
		}
		cancel()
	}
	setState(s, StateNew)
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
	s := e.srv.session(sid)
	waitFor(t, "the stream", func() bool { return locked(&s.mu, func() bool { return s.stream != nil }) })
	cancel()
	for range lines {
	}
	waitFor(t, "the stream to close", func() bool { return locked(&s.mu, func() bool { return s.stream == nil }) })
}

func TestAStreamThatTheClientDoesNotReadEndsWithItsSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(_ *Config, o *Options) { o.Heartbeat = 50 * time.Millisecond })
	sid := e.open()
	ended := make(chan struct{})
	get := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.srv.ServeHTTP(w, r)
		close(ended)
	}))
	t.Cleanup(get.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, get.URL+"/p/mcp", nil)
	must(t, err)
	s := e.srv.session(sid)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(HeaderSession, s.secret)
	resp, err := get.Client().Do(req)
	must(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	// More than the sockets hold, so that the write of the stream waits for the client.
	for range 7 {
		s.Notify(strings.Repeat("x", 1<<20))
	}

	s.end("test")

	select {
	case <-ended:
	case <-time.After(wait):
		t.Error("the stream still waits for its client after the session's end")
	}
}

func TestLogWriterAndTruncate(t *testing.T) {
	t.Parallel()
	w := &logWriter{log: mustNew(t, Config{}, Options{}).opt.Log, session: "s"}
	if n, err := w.Write([]byte("a\nb\n")); n != 4 || err != nil {
		t.Errorf("Write = %d, %v", n, err)
	}
	long, limit := strings.Repeat("x", 1001), strings.Repeat("x", 1000)
	// A line of exactly 1000 bytes stays whole.
	for in, want := range map[string]string{long: limit + "...", limit: limit, "short": "short"} {
		if got := truncate([]byte(in)); got != want {
			t.Errorf("truncate of %d bytes gives %d bytes, want %d", len(in), len(got), len(want))
		}
	}
}

func TestNewSessionIDIsTheHandleAndASecret(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(_ *Config, o *Options) { o.NewID = nil })
	e.client = e.http.Client()
	a, b := e.do(http.MethodPost, "", initBody).header.Get(HeaderSession), e.do(http.MethodPost, "", initBody).header.Get(HeaderSession)
	if a == b || len(a) != handleLen+1+26 || e.srv.session(handleOf(a)) == nil {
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
	got := []int{CodeSessionEnding, CodeServerStopped, CodeServerStart, CodeCallTimeout, CodeSessionLimit, CodeNoMemory, CodeDraining, CodeReplyTooLarge, CodeClientLimit}
	if want := []int{-32001, -32002, -32003, -32004, -32005, -32006, -32007, -32008, -32009}; !slices.Equal(got, want) {
		t.Errorf("codes = %v, want %v", got, want)
	}
}

func TestInstructionsPassThrough(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := e.do(http.MethodPost, "", initBody)
	if strings.Contains(string(r.msgs[0].Result), "instructions") {
		t.Errorf("no instructions from the server must give none: %s", r.msgs[0].Result)
	}
	ep := e.srv.kinds["p"].main()
	probe := ep.probed()
	probe.Instructions = "Use the tools."
	ep.setProbe(probe)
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
	if e.srv.session(sid) == nil {
		t.Fatal("a session idle for exactly the timeout must stay")
	}
	e.clock.Add(time.Nanosecond)
	e.srv.Reap()
	if e.srv.session(sid) != nil {
		t.Fatal("a session idle for longer must end")
	}
}

func TestOldServerExitDoesNotBreakTheSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.srv.session(sid)
	old, err := s.start(context.Background())
	must(t, err)
	old.Stop(time.Second)
	e.tool(sid, "whoami") // binds a new server
	s.watch(old)          // the old server's exit arrives late
	if s.State() != StateBound {
		t.Errorf("state = %s, want bound", s.State())
	}
}

func TestEndRunsOnce(t *testing.T) {
	t.Parallel()
	var log lockedLog
	e := newEnv(t, func(_ *Config, o *Options) { o.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	sid := e.open()
	s := e.srv.session(sid)
	s.end("first")
	s.end("second")
	if n := strings.Count(log.String(), "session end"); n != 1 {
		t.Errorf("%d end entries, want 1:\n%s", n, log.String())
	}
}

// MCP lets a server ping its client before the handshake ends. The gateway is that client, at the probe and in a
// session.
func TestAServerThatPingsBeforeTheHandshakeStarts(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) {
			k.Server.Env = map[string]string{testmcp.EnvVar: testmcp.ModePingInit}
			k.CallTimeout = conf.Duration(wait)
		})
	})

	m := e.tool(e.open(), "whoami")

	if m.Error != nil {
		t.Fatalf("whoami = %+v", m)
	}
}

// starterCap is a capability that must see each new server process before the agent's first call reaches it.
type starterCap struct{}

func (starterCap) Name() string                      { return "workspace" }
func (starterCap) Started(context.Context, *Session) {}

func TestTheClientCancelsACallWhoseServerStillStarts(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) {
			k.Capabilities, k.Workspace = []string{"workspace"}, "scratch"
			k.Server.Env = map[string]string{testmcp.EnvVar: testmcp.ModeHangInit}
		})
		o.Capabilities = map[string]Factory{"workspace": func(CapabilityEnv) (Capability, error) { return starterCap{}, nil }}
	})
	sid := e.open()
	got := e.slowCall(t, sid)

	e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow-1"}}`)

	if r := receive(t, got); len(r.msgs) != 1 || r.msgs[0].Error == nil {
		t.Fatalf("the cancelled call = %d %s, want an error", r.status, r.body)
	}
}
