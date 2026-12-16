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
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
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
}

func testConfig(tb testing.TB, mode string) Config {
	tb.Helper()
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":` + quote(tb.TempDir()) + `,
		"allowedOrigins":["https://portal.example"],
		"kinds":{"p":{"server":{"command":[` + quote(os.Args[0]) + `],
			"env":{"` + testmcp.EnvVar + `":"` + mode + `","SWITCHBOARD_EXTRA":"x"}},"stopGrace":"5s"}}}`))
	if err != nil {
		tb.Fatal(err)
	}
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
	s, err := New(cfg, opt)
	if err != nil {
		tb.Fatal(err)
	}
	return s
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func newEnv(tb testing.TB, change func(*Config, *Options)) *env {
	tb.Helper()
	cfg := testConfig(tb, testmcp.ModeServe)
	clock := &fakeClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	n := 0
	var idMu sync.Mutex
	opt := Options{Now: clock.Now, NewID: func() string {
		idMu.Lock()
		defer idMu.Unlock()
		n++
		return fmt.Sprintf("S%04d", n)
	}}
	if change != nil {
		change(&cfg, &opt)
	}
	srv := mustNew(tb, cfg, opt)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		tb.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	tb.Cleanup(ts.Close)
	tb.Cleanup(srv.Shutdown)
	return &env{t: tb, srv: srv, http: ts, url: ts.URL + "/p/mcp", clock: clock, cfg: cfg}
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
	if err != nil {
		e.t.Fatal(err)
	}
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
	resp, err := e.http.Client().Do(req)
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

// open initializes a session and returns its id.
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

func (e *env) session(sid string) *Session {
	e.t.Helper()
	e.srv.mu.Lock()
	defer e.srv.mu.Unlock()
	return e.srv.sessions[sid]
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
	if err := json.Unmarshal(m.Result, &r); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(HeaderSession, sid)
	resp, err := e.http.Client().Do(req) //nolint:bodyclose // The reader goroutine below closes it.
	if err != nil {
		e.t.Fatal(err)
	}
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
