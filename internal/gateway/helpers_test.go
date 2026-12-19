package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(runnertest.Commands)
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

// wait is how long a test waits for a signal before it fails.
const wait = 30 * time.Second

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type env struct {
	t     testing.TB
	srv   *Server
	http  *httptest.Server
	url   string
	clock *fakeClock
	cfg   Config
	// client names each session by its handle, and sends the secret id of a handle that it got.
	client *http.Client
}

func testConfig(tb testing.TB) Config {
	tb.Helper()
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":` + quote(tb.TempDir()) + `,
		"allowedOrigins":["https://portal.example"],
		"kinds":{"p":{"server":{"command":[` + quote(os.Args[0]) + `],
			"env":{"` + testmcp.EnvVar + `":"` + testmcp.ModeServe + `","SWITCHBOARD_EXTRA":"x"}},"stopGrace":"5s"}}}`))
	must(tb, err)
	return c
}

// editKind changes the test kind "p" of a config.
func editKind(c *Config, f func(k *Kind)) {
	k := c.Kinds["p"]
	f(&k)
	c.Kinds["p"] = k
}

func mustNew(tb testing.TB, cfg Config, opt Options) *Server {
	tb.Helper()
	if cfg.StateDir == "" {
		cfg.StateDir = tb.TempDir()
	}
	s, err := New(cfg, opt)
	must(tb, err)
	return s
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func newEnv(tb testing.TB, change func(*Config, *Options)) *env {
	tb.Helper()
	cfg := testConfig(tb)
	clock := &fakeClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	var n atomic.Int64
	opt := Options{Now: clock.Now, NewID: func() string { return fmt.Sprintf("S%04d", n.Add(1)) }}
	if change != nil {
		change(&cfg, &opt)
	}
	srv := mustNew(tb, cfg, opt)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	must(tb, srv.Probe(ctx))
	ts := httptest.NewServer(srv)
	tb.Cleanup(ts.Close)
	tb.Cleanup(srv.Shutdown)
	return &env{t: tb, srv: srv, http: ts, url: ts.URL + "/p/mcp", clock: clock, cfg: cfg, client: gatewaytest.Client(ts.Client())}
}

type reply struct {
	status int
	header http.Header
	body   []byte
	msgs   []jsonrpc.Message
}

func (e *env) do(method, sid, body string, headers ...string) reply {
	e.t.Helper()
	return e.doCtx(context.Background(), method, sid, body, headers...)
}

func (e *env) doCtx(ctx context.Context, method, sid, body string, headers ...string) reply {
	e.t.Helper()
	r, err := e.send(ctx, method, sid, body, headers...)
	must(e.t, err)
	return r
}

// send is do without a test failure, for use on other goroutines.
func (e *env) send(ctx context.Context, method, sid, body string, headers ...string) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.url, strings.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		req.Header.Set(HeaderSession, sid)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		return reply{}, err
	}
	r := reply{status: resp.StatusCode, header: resp.Header, body: buf.Bytes()}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		r.msgs, _, err = jsonrpc.Parse(r.body)
		if err != nil {
			return r, fmt.Errorf("reply %s: %w", r.body, err)
		}
	}
	return r, nil
}

const initBody = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"tester","version":"1"}}}`

// open initializes a session and returns its handle.
func (e *env) open() string {
	e.t.Helper()
	r := e.do(http.MethodPost, "", initBody)
	if r.status != http.StatusOK || r.header.Get(HeaderSession) == "" {
		e.t.Fatalf("initialize: %d %s", r.status, r.body)
	}
	return r.header.Get(HeaderSession)
}

// call sends one request and returns its response.
func (e *env) call(sid, method, params string) jsonrpc.Message {
	e.t.Helper()
	r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":"c1","method":"`+method+`","params":`+params+`}`)
	if r.status != http.StatusOK || len(r.msgs) != 1 {
		e.t.Fatalf("%s: %d %s", method, r.status, r.body)
	}
	if string(r.msgs[0].ID) != `"c1"` {
		e.t.Fatalf("%s: reply id %s, want \"c1\"", method, r.msgs[0].ID)
	}
	return r.msgs[0]
}

func (e *env) tool(sid, name string) jsonrpc.Message {
	e.t.Helper()
	return e.call(sid, "tools/call", `{"name":"`+name+`","arguments":{}}`)
}

func text(t *testing.T, m jsonrpc.Message) string {
	t.Helper()
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if m.Error != nil {
		t.Fatalf("error reply: %v", m.Error)
	}
	if err := json.Unmarshal(m.Result, &r); err != nil || len(r.Content) != 1 {
		t.Fatalf("result %s: %v", m.Result, err)
	}
	return r.Content[0].Text
}

func toolNames(t *testing.T, m jsonrpc.Message) []string {
	t.Helper()
	var r struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	must(t, json.Unmarshal(m.Result, &r))
	names := make([]string, 0, len(r.Tools))
	for _, tool := range r.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// stream opens the GET stream of a session. It gives the status, the headers, and the data lines and comment lines
// on a channel. The channel closes when the stream ends.
func (e *env) stream(ctx context.Context, sid string) (int, http.Header, <-chan string) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.url, nil)
	must(e.t, err)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(HeaderSession, sid)
	resp, err := e.client.Do(req) //nolint:bodyclose // The reader goroutine below closes it.
	must(e.t, err)
	lines := make(chan string, 100)
	go func() {
		defer close(lines)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if l := sc.Text(); strings.HasPrefix(l, "data: ") || strings.HasPrefix(l, ":") {
				lines <- l
			}
		}
	}()
	return resp.StatusCode, resp.Header, lines
}

// nextData skips comment lines and gives the next data line without its "data: " prefix.
func nextData(t *testing.T, lines <-chan string) string {
	t.Helper()
	for {
		if l := next(t, lines); strings.HasPrefix(l, "data: ") {
			return strings.TrimPrefix(l, "data: ")
		}
	}
}

func next(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case l, ok := <-lines:
		if !ok {
			t.Fatal("the stream ended")
		}
		return l
	case <-time.After(wait):
		t.Fatal("nothing on the stream")
	}
	return ""
}

// waitFor polls a condition: the gateway's work happens on other goroutines.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		<-time.After(5 * time.Millisecond)
	}
}

// lockedLog is a log destination that many goroutines may write.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// must fails the test on an error.
func must(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatal(err)
	}
}

// writeFile writes a file for a test.
func writeFile(tb testing.TB, path, body string) {
	tb.Helper()
	must(tb, os.WriteFile(path, []byte(body), 0o600))
}

// setState puts a session in a state, as if its life had reached it.
func setState(s *Session, st State) {
	s.mu.Lock()
	s.state = st
	s.mu.Unlock()
}

// inflight counts the calls of a session that wait for the server.
func inflight(s *Session) int { return locked(&s.mu, func() int { return len(s.inflight) }) }

// decode reads the text of a tool result as JSON.
func decode[T any](t *testing.T, m jsonrpc.Message) T {
	t.Helper()
	var v T
	must(t, json.Unmarshal([]byte(text(t, m)), &v))
	return v
}

// sendAsync sends a POST on another goroutine. The reply comes on the channel.
func (e *env) sendAsync(sid, body string) <-chan reply {
	got := make(chan reply, 1)
	go func() {
		r, _ := e.send(context.Background(), http.MethodPost, sid, body)
		got <- r
	}()
	return got
}

// slowCall starts a call of the slow tool, with the id "slow-1". It returns once the call waits for the server.
func (e *env) slowCall(t *testing.T, sid string) <-chan reply {
	t.Helper()
	got := e.sendAsync(sid, `{"jsonrpc":"2.0","id":"slow-1","method":"tools/call","params":{"name":"slow"}}`)
	s := e.srv.session(sid)
	waitFor(t, "the slow call", func() bool { return inflight(s) == 1 })
	return got
}

// receive waits for a reply on a channel.
func receive(t *testing.T, got <-chan reply) reply {
	t.Helper()
	select {
	case r := <-got:
		return r
	case <-time.After(wait):
		t.Fatal("the call did not return")
	}
	return reply{}
}
