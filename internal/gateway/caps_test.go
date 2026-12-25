package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// fakeCap records its hooks. Its errors make each hook fail.
type fakeCap struct {
	mu                                 sync.Mutex
	calls                              []string
	openErr, prepErr, endErr, checkErr error
	recoverErr                         error
	tools                              []Tool
}

func (f *fakeCap) Name() string { return "workspace" }

func (f *fakeCap) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeCap) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeCap) Open(s *Session, q url.Values) error {
	f.record("open " + q.Get("x"))
	s.Value("fake", func() any { return q.Get("x") })
	return f.openErr
}

func (f *fakeCap) Prepare(_ context.Context, s *Session) error {
	f.record("prepare")
	dir := filepath.Join(s.Dir(), "elsewhere")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	s.SetWorkdir(dir)
	return f.prepErr
}

func (f *fakeCap) End(ctx context.Context, _ *Session, reason string) error {
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) < 5*time.Minute {
		f.record("short deadline")
	}
	f.record("end " + reason)
	return f.endErr
}

func (f *fakeCap) Release(*Session) { f.record("release") }

func (f *fakeCap) Recover(s *Session) error {
	f.record("recover " + s.Client())
	return f.recoverErr
}

func (f *fakeCap) Tools() []Tool { return f.tools }

func (f *fakeCap) Status(s *Session) any {
	return map[string]any{"x": s.Value("fake", func() any { return nil })}
}

func (f *fakeCap) CheckCall(_ context.Context, _ *Session, tool string, _ json.RawMessage) error {
	f.record("check " + tool)
	return f.checkErr
}

// workspaceFactory makes the capability "workspace" with the result c, err.
func workspaceFactory(c Capability, err error) map[string]Factory {
	return map[string]Factory{"workspace": func(CapabilityEnv) (Capability, error) { return c, err }}
}

func capEnv(t *testing.T, f *fakeCap) *env {
	t.Helper()
	return newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) { k.Capabilities = []string{"workspace"}; k.Workspace = "scratch" })
		o.Capabilities = workspaceFactory(f, nil)
	})
}

func TestCapabilityHooks(t *testing.T) {
	t.Parallel()
	f := &fakeCap{tools: []Tool{{
		Definition: json.RawMessage(`{"name":"fake_tool","inputSchema":{"type":"object"}}`),
		Call: func(_ context.Context, _ *Session, args json.RawMessage) (string, error) {
			return "args " + string(args), nil
		},
	}}}
	e := capEnv(t, f)
	e.url += "?x=1"
	sid := e.open()
	for params, want := range map[string]string{
		`{"name":"fake_tool","arguments":{}}`:      "args {}",
		`{"name":"fake_tool"}`:                     "args {}",
		`{"name":"fake_tool","arguments":null}`:    "args {}",
		`{"name":"fake_tool","arguments":{"a":1}}`: `args {"a":1}`,
	} {
		if got := text(t, e.call(sid, "tools/call", params)); got != want {
			t.Errorf("fake_tool %s = %q, want %q", params, got, want)
		}
	}
	if w := decode[testmcp.Whoami](t, e.tool(sid, "whoami")); !strings.HasSuffix(w.Dir, "/elsewhere") {
		t.Errorf("Prepare must set the work directory: %q", w.Dir)
	}
	st := decode[Status](t, e.tool(sid, "workspace_status"))
	if got, _ := st.Capabilities["workspace"].(map[string]any); got["x"] != "1" {
		t.Errorf("status = %+v", st.Capabilities)
	}
	if !strings.Contains(strings.Join(toolNames(t, e.call(sid, "tools/list", `{}`)), " "), "fake_tool") {
		t.Error("tools/list must have fake_tool")
	}
	e.srv.session(sid).end("test")
	want := []string{"open 1", "check whoami", "prepare", "end test", "release"}
	if got := f.seen(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("hooks = %v, want %v", got, want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	events := e.srv.EventsSince(ctx, 0)
	if len(events) != 2 || events[0].Type != EventSessionStart || events[0].Detail != "tester" || events[1].Type != EventSessionEnd || events[1].Detail != "ended: test" {
		t.Errorf("events = %+v", events)
	}
}

func TestCapabilityRefusals(t *testing.T) {
	t.Parallel()
	f := &fakeCap{openErr: errors.New("no thanks")}
	e := capEnv(t, f)
	r := e.do(http.MethodPost, "", initBody)
	if r.status != http.StatusBadRequest || r.msgs[0].Error.Code != jsonrpc.CodeInvalidParams || r.msgs[0].Error.Message != "no thanks" {
		t.Errorf("refused open: %d %s", r.status, r.body)
	}
	if n := len(e.srv.sessions); n != 0 {
		t.Errorf("%d sessions after a refused open", n)
	}
	if got := f.seen(); strings.Join(got, ",") != "open ,release" {
		t.Errorf("hooks = %v", got)
	}

	f.openErr, f.checkErr = nil, errors.New("not that tool")
	sid := e.open()
	m := e.tool(sid, "whoami")
	if m.Error != nil || !strings.Contains(string(m.Result), `"isError":true`) || text(t, m) != "not that tool" {
		t.Errorf("refused call = %+v", m)
	}
	if e.srv.session(sid).State() != StateNew {
		t.Error("a refused call must not bind")
	}

	f.checkErr, f.prepErr = nil, errors.New("no workspace")
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStart || !strings.Contains(m.Error.Message, "workspace: no workspace") {
		t.Errorf("failed prepare = %+v", m)
	}
}

func TestEndStepFailureParks(t *testing.T) {
	t.Parallel()
	f := &fakeCap{endErr: errors.New("push failed")}
	var log lockedLog
	e := newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) { k.Capabilities = []string{"workspace"} })
		o.Capabilities = workspaceFactory(f, nil)
		o.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	sid := e.open()
	e.tool(sid, "whoami")
	s := e.srv.session(sid)
	s.end("idle")
	if s.State() != StateParked {
		t.Errorf("state = %s, want parked", s.State())
	}
	if got := e.srv.AuditTail(1, nil); len(got) != 1 || got[0].Action != "session.end" || got[0].Result != "parked" {
		t.Errorf("audit = %+v", got)
	}
	if _, err := os.Stat(s.Dir()); err != nil {
		t.Errorf("a parked session keeps its directory: %v", err)
	}
	if !strings.Contains(log.String(), "push failed") {
		t.Errorf("log = %s", log.String())
	}
	// A session that never bound has nothing to save: no end step runs.
	sid2 := e.open()
	f.endErr = nil
	before := len(f.seen())
	e.srv.session(sid2).end("idle")
	for _, c := range f.seen()[before:] {
		if strings.HasPrefix(c, "end") {
			t.Errorf("an end step ran for a session that never bound: %v", f.seen()[before:])
		}
	}
}

// heldCap holds the lock of a session from its Release on, so the end path stops before the final state.
type heldCap struct{ *fakeCap }

func (heldCap) Release(s *Session) { s.mu.Lock() }

func TestAParkedSessionHasItsReasonBeforeItsFinalState(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) { k.Capabilities = []string{"workspace"} })
		o.Capabilities = workspaceFactory(heldCap{&fakeCap{endErr: errors.New("push failed")}}, nil)
	})
	sid := e.open()
	e.tool(sid, "whoami")
	s := e.srv.session(sid)

	s.endLater("idle")

	defer s.mu.Unlock()
	waitFor(t, "the session to leave the list", func() bool { return e.srv.session(sid) == nil })
	info, err := e.srv.SessionByID(sid)
	if err != nil || info.State != StateParked || info.Reason != "idle" {
		t.Fatalf("session = %+v, %v, want it parked with the reason idle", info, err)
	}
	if s.state != StateEnding {
		t.Fatalf("state = %s, want ending", s.state)
	}
}

func TestKindErrors(t *testing.T) {
	t.Parallel()
	base := testConfig(t)
	editKind(&base, func(k *Kind) { k.Capabilities = []string{"workspace"} })
	dup := Tool{Definition: json.RawMessage(`{"name":"workspace_status"}`)}
	for name, opt := range map[string]Options{
		"no factory":          {},
		"factory error":       {Capabilities: workspaceFactory(nil, errors.New("broken"))},
		"tool twice":          {Capabilities: workspaceFactory(&fakeCap{tools: []Tool{dup}}, nil)},
		"tool without a name": {Capabilities: workspaceFactory(&fakeCap{tools: []Tool{{Definition: json.RawMessage(`{}`)}}}, nil)},
	} {
		if _, err := New(base, opt); err == nil {
			t.Errorf("%s: New must fail", name)
		}
	}
}

// slowEnder is a capability whose end step says that it runs, then waits for release, as a slow push does.
type slowEnder struct{ running, release chan struct{} }

func (slowEnder) Name() string { return "workspace" }

func (e slowEnder) End(context.Context, *Session, string) error {
	close(e.running)
	<-e.release
	return nil
}

func TestShutdownWaitsForTheEndStepsThatTheReaperStarted(t *testing.T) {
	t.Parallel()
	c := slowEnder{running: make(chan struct{}), release: make(chan struct{})}
	e := newEnv(t, func(cfg *Config, o *Options) {
		editKind(cfg, func(k *Kind) { k.Capabilities, k.Workspace = []string{"workspace"}, "scratch" })
		o.Capabilities = workspaceFactory(c, nil)
	})
	sid := e.open()
	e.tool(sid, "whoami")
	e.clock.Add(DefaultIdleTimeout + time.Second)
	go e.srv.Reap()
	<-c.running
	time.AfterFunc(50*time.Millisecond, func() { close(c.release) })

	e.srv.Shutdown()

	if e.srv.session(sid) != nil {
		t.Error("Shutdown returned while the session's end step ran")
	}
}
