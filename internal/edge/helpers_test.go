package edge_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Altirix/switchboard/internal/edge"
	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// upstream is an MCP server behind the edge. It speaks the 2025 versions, with sessions.
type upstream struct {
	tools        []string
	instructions string
	// call answers a tools/call with a result, as JSON. Without it, the result has the tool and its arguments.
	call func(r *http.Request, tool string, args json.RawMessage) string
	// events makes each answer an event stream.
	events bool
	// noSessions makes a server that gives no session id.
	noSessions bool

	mu       sync.Mutex
	sessions int
	valid    string
	seen     []jsonrpc.Message
	headers  []http.Header
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m jsonrpc.Message
	_ = json.Unmarshal(body, &m)
	u.mu.Lock()
	u.seen = append(u.seen, m)
	u.headers = append(u.headers, r.Header.Clone())
	if m.Method == "initialize" && !u.noSessions {
		u.sessions++
		u.valid = "session-" + strconv.Itoa(u.sessions)
		w.Header().Set("Mcp-Session-Id", u.valid)
	}
	known := m.Method == "initialize" || r.Header.Get("Mcp-Session-Id") == u.valid
	u.mu.Unlock()
	if !known {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	var res string
	switch m.Method {
	case "initialize":
		b, _ := json.Marshal(u.instructions)
		res = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"up","version":"1"},"instructions":` + string(b) + `}`
	case "tools/list":
		var tools []map[string]any
		for _, name := range u.tools {
			tools = append(tools, map[string]any{"name": name, "description": "does " + name, "inputSchema": map[string]any{"type": "object"}})
		}
		b, _ := json.Marshal(map[string]any{"tools": tools})
		res = string(b)
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if u.call != nil {
			res = u.call(r, p.Name, p.Arguments)
		} else {
			b, _ := json.Marshal(p.Name + " " + string(p.Arguments))
			res = `{"content":[{"type":"text","text":` + string(b) + `}]}`
		}
	default:
		w.WriteHeader(http.StatusAccepted)
		return
	}
	answer := `{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":` + res + `}`
	if u.events {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\nid: 1\ndata: "+answer+"\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, answer)
}

// restart makes the server forget its session.
func (u *upstream) restart() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.valid = "none"
}

// got gives the messages of a method that the server got.
func (u *upstream) got(method string) []jsonrpc.Message {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []jsonrpc.Message
	for _, m := range u.seen {
		if m.Method == method {
			out = append(out, m)
		}
	}
	return out
}

func (u *upstream) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(u)
	t.Cleanup(srv.Close)
	return srv.URL + "/mcp"
}

// syncBuffer is a log that tests read while the edge writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

// calls gives the lines of the call log.
func (b *syncBuffer) calls(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for line := range strings.Lines(b.b.String()) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if m["msg"] == "tool call" {
			out = append(out, m)
		}
	}
	return out
}

// testEdge is an edge on a test server.
type testEdge struct {
	t       *testing.T
	url     string
	log     *syncBuffer
	metrics http.Handler
}

// newEdge starts an edge with the config, which is JSON.
func newEdge(t *testing.T, opt edge.Options, config string) *testEdge {
	t.Helper()
	cfg, err := edge.ParseConfig([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	log := &syncBuffer{}
	opt.Log, opt.Version = slog.New(slog.NewJSONHandler(log, nil)), "1.2.3"
	e := edge.New(cfg, opt)
	srv := httptest.NewServer(e.Handler(cfg.Listeners["mcp"]))
	t.Cleanup(srv.Close)
	return &testEdge{t: t, url: srv.URL, log: log, metrics: e.Metrics()}
}

type reply struct {
	status int
	header http.Header
	body   string
	msg    jsonrpc.Message
}

// post sends a body to a path as alice. headers are pairs of a name and a value. An empty value removes a header.
func (e *testEdge) post(path, body string, headers ...string) reply {
	e.t.Helper()
	return e.do(http.MethodPost, path, body, headers...)
}

func (e *testEdge) do(method, path, body string, headers ...string) reply {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("X-Mcp-Client", "alice")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
		if headers[i+1] == "" {
			req.Header.Del(headers[i])
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	r := reply{status: resp.StatusCode, header: resp.Header, body: string(b)}
	_ = json.Unmarshal(b, &r.msg)
	return r
}

// scrape gives the text of /metrics.
func (e *testEdge) scrape() string {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.metrics.ServeHTTP(rec, httptest.NewRequestWithContext(e.t.Context(), http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// toolNames gives the names in the answer to tools/list.
func (r reply) toolNames(t *testing.T) string {
	t.Helper()
	var res struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(r.msg.Result, &res); err != nil {
		t.Fatalf("tools/list gave %d %s", r.status, r.body)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return strings.Join(names, " ")
}

const (
	listBody = `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`
	oneMCP   = `"listeners":{"mcp":{"address":"127.0.0.1:0"}}`
)

func callBody(tool, args string) string {
	return `{"jsonrpc":"2.0","id":"c1","method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
}
