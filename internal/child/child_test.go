package child

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, detachCommands)
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

// wait is how long a test waits for a signal before it fails. It is long, so a slow machine does not fail a test.
const wait = 30 * time.Second

type collector struct {
	mu   sync.Mutex
	msgs []jsonrpc.Message
	bad  [][]byte
	got  chan struct{}
}

func newCollector() *collector { return &collector{got: make(chan struct{}, 100)} }

func (c *collector) onMessage(m jsonrpc.Message) {
	c.mu.Lock()
	c.msgs = append(c.msgs, m)
	c.mu.Unlock()
	c.got <- struct{}{}
}

func (c *collector) onBadLine(b []byte) {
	c.mu.Lock()
	c.bad = append(c.bad, b)
	c.mu.Unlock()
	c.got <- struct{}{}
}

// snapshot gives copies of what the collector got so far.
func (c *collector) snapshot() ([]jsonrpc.Message, [][]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.msgs), slices.Clone(c.bad)
}

func (c *collector) next(t *testing.T) {
	t.Helper()
	select {
	case <-c.got:
	case <-time.After(wait):
		t.Fatal("no message from the child")
	}
}

func start(t *testing.T, mode string, c *collector) *Process {
	t.Helper()
	spec := Spec{
		Path: os.Args[0],
		Dir:  t.TempDir(),
		Env:  []string{testmcp.EnvVar + "=" + mode, "SWITCHBOARD_SESSION=s1"},
	}
	if c != nil {
		spec.OnMessage, spec.OnBadLine = c.onMessage, c.onBadLine
	}
	p, err := Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Stop(wait) })
	return p
}

func call(t *testing.T, p *Process, method, params string) jsonrpc.Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	m, err := p.Call(ctx, method, json.RawMessage(params))
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return m
}

func toolText(t *testing.T, m jsonrpc.Message) string {
	t.Helper()
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(m.Result, &r); err != nil || len(r.Content) != 1 {
		t.Fatalf("result %s: %v", m.Result, err)
	}
	return r.Content[0].Text
}

func TestCallAndEnvironment(t *testing.T) {
	t.Parallel()
	p := start(t, testmcp.ModeServe, nil)
	init := call(t, p, "initialize", `{"protocolVersion":"2025-06-18"}`)
	if init.Kind() != jsonrpc.Response || init.Error != nil || string(init.ID) != "1" {
		t.Fatalf("initialize = %+v", init)
	}
	var w testmcp.Whoami
	if err := json.Unmarshal([]byte(toolText(t, call(t, p, "tools/call", `{"name":"whoami"}`))), &w); err != nil {
		t.Fatal(err)
	}
	if w.Dir != p.backend.(*local).cmd.Dir {
		t.Errorf("dir = %q, want %q", w.Dir, p.backend.(*local).cmd.Dir)
	}
	if len(w.Env) != 1 || w.Env["SWITCHBOARD_SESSION"] != "s1" {
		t.Errorf("env = %v, want only SWITCHBOARD_SESSION=s1", w.Env)
	}
	if w.Inits != 1 {
		t.Errorf("inits = %d", w.Inits)
	}
	if m := call(t, p, "nothing", `{}`); m.Error == nil || m.Error.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("unknown method = %+v", m)
	}
	bad := json.RawMessage(`{`)
	if p.Send(context.Background(), jsonrpc.Message{ID: bad}) == nil || p.Abandon(context.Background(), bad, "x") == nil {
		t.Error("an id that is not JSON must fail")
	}
}

func TestNotificationsAndRequestsGoToOnMessage(t *testing.T) {
	t.Parallel()
	c := newCollector()
	p := start(t, testmcp.ModeServe, c)
	if got := toolText(t, call(t, p, "tools/call", `{"name":"notify"}`)); got != "notified" {
		t.Fatalf("notify = %q", got)
	}
	c.next(t)
	id, ch, err := p.Begin(context.Background(), "tools/call", json.RawMessage(`{"name":"ask"}`))
	if err != nil {
		t.Fatal(err)
	}
	c.next(t)
	msgs, _ := c.snapshot()
	if len(msgs) != 2 || msgs[0].Method != "notifications/message" || msgs[1].Method != "roots/list" || msgs[1].Kind() != jsonrpc.Request {
		t.Fatalf("messages = %+v", msgs)
	}
	resp, err := jsonrpc.NewResult(msgs[1].ID, map[string]any{"roots": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Send(context.Background(), resp); err != nil {
		t.Fatal(err)
	}
	m := <-ch
	if string(m.ID) != string(id) || !strings.Contains(toolText(t, m), `"roots":[]`) {
		t.Fatalf("ask = %+v", m)
	}
}

func TestContextEndCancelsTheCall(t *testing.T) {
	t.Parallel()
	c := newCollector()
	p := start(t, testmcp.ModeServe, c)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := p.Call(ctx, "tools/call", json.RawMessage(`{"name":"slow","_meta":{"progressToken":"t1"}}`))
		errc <- err
	}()
	c.next(t) // the progress notification: the call is running
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// The fake ends the slow call only on notifications/cancelled. A clean Stop proves that it got one:
	// its Serve loop waits for every call before it exits.
	p.Stop(wait)
	if err := p.Err(); err != nil {
		t.Fatalf("exit error %v: the slow call did not end", err)
	}
	p.mu.Lock()
	n := len(p.pending)
	p.mu.Unlock()
	if n != 0 {
		t.Errorf("%d calls still pending", n)
	}
}

func TestExitEndsWaitingCalls(t *testing.T) {
	t.Parallel()
	c := newCollector()
	p := start(t, testmcp.ModeServe, c)
	_, slow, err := p.Begin(context.Background(), "tools/call", json.RawMessage(`{"name":"slow","_meta":{"progressToken":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	c.next(t)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if _, err := p.Call(ctx, "tools/call", json.RawMessage(`{"name":"exit"}`)); !errors.Is(err, ErrExited) {
		t.Fatalf("exit call: %v, want ErrExited", err)
	}
	if _, ok := <-slow; ok {
		t.Error("the slow call got a value, want a closed channel")
	}
	<-p.Done()
	if p.Err() == nil {
		t.Error("exit code 3 must give an error")
	}
	if _, _, err := p.Begin(ctx, "ping", nil); !errors.Is(err, ErrExited) {
		t.Errorf("Begin after exit: %v", err)
	}
	if _, err := p.Call(ctx, "ping", nil); !errors.Is(err, ErrExited) {
		t.Errorf("Call after exit: %v", err)
	}
	if err := p.Send(ctx, jsonrpc.NewNotification("x", nil)); err == nil {
		t.Error("Send after exit must fail")
	}
}

func TestBadLines(t *testing.T) {
	t.Parallel()
	c := newCollector()
	p := start(t, testmcp.ModeNoise, c)
	c.next(t)
	if _, bad := c.snapshot(); len(bad) != 1 || string(bad[0]) != "starting up, not JSON" {
		t.Fatalf("bad lines = %q", bad)
	}
	// Lines that parse but are not single valid messages.
	for _, line := range []string{`[{"jsonrpc":"2.0","method":"x"}]`, `{"jsonrpc":"1.0","method":"x"}`} {
		p.handleLine([]byte(line))
		c.next(t)
	}
	if _, bad := c.snapshot(); len(bad) != 3 {
		t.Errorf("%d bad lines, want 3", len(bad))
	}
	// A response for an id that nobody waits for is dropped.
	p.handleLine([]byte(`{"jsonrpc":"2.0","id":99,"result":{}}`))
	// Without callbacks, bad lines and messages are dropped.
	q := start(t, testmcp.ModeNoise, nil)
	q.handleLine([]byte(`{"jsonrpc":"2.0","method":"x"}`))
	call(t, q, "ping", `{}`)
}

func TestLineOverTheLimitStopsTheChild(t *testing.T) {
	t.Parallel()
	p, err := Start(Spec{
		Path:       os.Args[0],
		Env:        []string{testmcp.EnvVar + "=" + testmcp.ModeHuge},
		MaxMessage: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if _, err := p.Call(ctx, "tools/call", json.RawMessage(`{"name":"whoami"}`)); !errors.Is(err, ErrExited) {
		t.Fatalf("err = %v, want ErrExited", err)
	}
	if p.Err() == nil {
		t.Error("a killed child must give an exit error")
	}
	p.Stop(wait) // Stop after exit returns at once.
}

func TestDefaultMaxMessage(t *testing.T) {
	t.Parallel()
	p := start(t, testmcp.ModeHuge, nil)
	if p.spec.MaxMessage != DefaultMaxMessage {
		t.Fatalf("MaxMessage = %d", p.spec.MaxMessage)
	}
	if got := toolText(t, call(t, p, "tools/call", `{"name":"whoami"}`)); len(got) < 2<<20 {
		t.Fatalf("whoami of %d bytes, want over 2 MiB", len(got))
	}
}

func TestStopKillsAChildThatIgnoresTerm(t *testing.T) {
	t.Parallel()
	p := start(t, testmcp.ModeStubborn, nil)
	call(t, p, "ping", `{}`)
	begin := time.Now()
	p.Stop(100 * time.Millisecond)
	if time.Since(begin) < 200*time.Millisecond {
		t.Error("Stop returned before two grace times: the child did not ignore SIGTERM")
	}
	if p.Err() == nil {
		t.Error("a killed child must give an exit error")
	}
}

func TestStartFails(t *testing.T) {
	t.Parallel()
	if _, err := Start(Spec{Path: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("Start of a missing binary must fail")
	}
}

func TestNilEnvironmentIsEmpty(t *testing.T) {
	t.Parallel()
	// A test binary that this test binary starts without the fake's variable exits at once with code 97.
	p, err := Start(Spec{Path: os.Args[0], Args: []string{"-test.run=^$"}})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	var exit *exec.ExitError
	if !errors.As(p.Err(), &exit) || exit.ExitCode() != 97 {
		t.Errorf("exit = %v, want code 97 from the recursion guard", p.Err())
	}
	if env := p.backend.(*local).cmd.Env; env == nil || len(env) != 0 {
		t.Fatalf("Env = %v, want empty and not nil", env)
	}
}

// startDeaf starts a child that reads no more input after its first tools/call.
func startDeaf(t *testing.T, writeTimeout time.Duration) *Process {
	t.Helper()
	p, err := Start(Spec{Path: os.Args[0], Env: []string{testmcp.EnvVar + "=" + testmcp.ModeDeaf}, WriteTimeout: writeTimeout})
	if err != nil {
		t.Fatal(err)
	}
	// The deaf child exits only on SIGTERM: a short grace makes Stop fast.
	t.Cleanup(func() { p.Stop(10 * time.Millisecond) })
	call(t, p, "ping", `{}`)
	if _, _, err := p.Begin(context.Background(), "tools/call", json.RawMessage(`{"name":"whoami"}`)); err != nil {
		t.Fatal(err)
	}
	return p
}

// big is a notification larger than the input pipe of a child.
var big = jsonrpc.NewNotification("x", json.RawMessage(`"`+strings.Repeat("b", 256<<10)+`"`))

// fillInput fills the input of a deaf child by hand, so that the next write waits.
func fillInput(t *testing.T, p *Process) {
	t.Helper()
	if err := p.stdin.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.stdin.Write(make([]byte, 4<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("fill = %v", err)
	}
}

// enteredInput tells when a write to the child's input begins.
type enteredInput struct {
	Input
	once    sync.Once
	entered chan struct{}
}

func (in *enteredInput) Write(b []byte) (int, error) {
	in.once.Do(func() { close(in.entered) })
	return in.Input.Write(b)
}

func TestSendStopsWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	p := startDeaf(t, wait)
	fillInput(t, p)
	in := &enteredInput{Input: p.stdin, entered: make(chan struct{})}
	p.stdin = in
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := make(chan error, 1)
	go func() { sent <- p.Send(ctx, big) }()
	// End the context only once the write has begun. The input is full, so the write waits for the child.
	select {
	case <-in.entered:
	case <-time.After(wait):
		t.Fatal("Send did not begin to write")
	}
	cancel()
	if err := <-sent; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("Send = %v, want the context's error and a kill", err)
	}
	// A write that waited for the child may leave part of a line in its input: Send killed it.
	select {
	case <-p.Done():
	case <-time.After(wait):
		t.Fatal("the child still runs: Send did not kill it")
	}
	if p.Err() == nil {
		t.Error("a killed child must give an exit error")
	}
}

func TestDeafChildIsKilled(t *testing.T) {
	t.Parallel()
	p := startDeaf(t, 100*time.Millisecond)
	fillInput(t, p)
	if err := p.Send(context.Background(), big); !errors.Is(err, ErrDeaf) {
		t.Fatalf("Send = %v, want ErrDeaf", err)
	}
	<-p.Done()
	if err := p.Send(context.Background(), big); err == nil {
		t.Error("Send after the kill must fail")
	}
}

func TestSendThatCannotStartLeavesTheChild(t *testing.T) {
	t.Parallel()
	p := start(t, testmcp.ModeServe, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Another writer holds the input.
	p.writing <- struct{}{}
	if err := p.Send(ctx, big); !errors.Is(err, context.Canceled) {
		t.Fatalf("Send while another writes = %v", err)
	}
	<-p.writing
	// The context ended before the write: no byte goes out, so the child lives.
	for range 10 {
		if err := p.Send(ctx, big); !errors.Is(err, context.Canceled) {
			t.Fatalf("Send with an ended context = %v", err)
		}
	}
	call(t, p, "ping", `{}`)
	if p.spec.WriteTimeout != DefaultWriteTimeout {
		t.Errorf("WriteTimeout = %s", p.spec.WriteTimeout)
	}
}

func TestSendWaitingForTheInputEndsWhenTheChildExits(t *testing.T) {
	t.Parallel()
	p := start(t, testmcp.ModeServe, nil)
	p.writing <- struct{}{} // Another writer holds the input.
	p.kill()
	<-p.Done()
	if err := p.Send(context.Background(), big); !errors.Is(err, ErrExited) {
		t.Errorf("Send = %v, want ErrExited", err)
	}
	<-p.writing
}
