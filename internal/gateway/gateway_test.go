package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestInitializeStartsNoServer(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	r := e.do(http.MethodPost, "", initBody)
	if r.status != http.StatusOK || r.header.Get(HeaderSession) != "S0001" {
		t.Fatalf("initialize: %d %v %s", r.status, r.header, r.body)
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools   *struct{} `json:"tools"`
			Logging *struct{} `json:"logging"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
	}
	must(t, json.Unmarshal(r.msgs[0].Result, &res))
	if res.ProtocolVersion != "2025-06-18" || res.Capabilities.Tools == nil || res.Capabilities.Logging == nil || res.ServerInfo.Name != "testmcp" {
		t.Errorf("result = %s", r.msgs[0].Result)
	}
	sess := e.srv.session("S0001")
	if sess.State() != StateNew || sess.client != "tester" {
		t.Errorf("session = %s, client %q", sess.State(), sess.client)
	}
	if _, err := os.Stat(sess.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the session directory exists before bind: %v", err)
	}
}

func TestVersionNegotiation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for asked, want := range map[string]string{"2025-03-26": "2025-03-26", "2024-11-05": "2025-06-18", "": "2025-06-18"} {
		body := strings.Replace(initBody, "2025-06-18", asked, 1)
		r := e.do(http.MethodPost, "", body)
		var res struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(r.msgs[0].Result, &res); err != nil || res.ProtocolVersion != want {
			t.Errorf("asked %q: got %q, want %q (%v)", asked, res.ProtocolVersion, want, err)
		}
	}
}

func TestToolsListBeforeBindUsesTheProbe(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	got := toolNames(t, e.call(sid, "tools/list", `{}`))
	want := []string{"whoami", "echo", "notify", "slow", "ask", "exit", "write", "dial", "check", "grow", "workspace_status", "workspace_restart"}
	if !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v", got, want)
	}
	if e.srv.session(sid).State() != StateNew {
		t.Error("tools/list must not bind")
	}
	if m := e.call(sid, "ping", `{}`); m.Error != nil || string(m.Result) != "{}" {
		t.Errorf("ping = %+v", m)
	}
}

func TestProbeReadsEveryPage(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.Kinds["p"].Server.Env[testmcp.EnvVar] = testmcp.ModePaged })
	if n := len(e.srv.kinds["p"].main().probed().Tools); n != 10 {
		t.Fatalf("probe found %d tools, want 10", n)
	}
	sid := e.open()
	e.tool(sid, "whoami")
	// Bound: the first page from the server, with the injected tools added.
	if got := toolNames(t, e.call(sid, "tools/list", `{}`)); !slices.Equal(got, []string{"whoami", "echo", "workspace_status", "workspace_restart"}) {
		t.Errorf("first page = %v", got)
	}
	// Later pages pass through without a change.
	if got := toolNames(t, e.call(sid, "tools/list", `{"cursor":"2"}`)); !slices.Equal(got, []string{"notify", "slow"}) {
		t.Errorf("second page = %v", got)
	}
}

func TestProbeFails(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*Config){
		"bad initialize": func(c *Config) { c.Kinds["p"].Server.Env[testmcp.EnvVar] = testmcp.ModeBadInit },
		"no binary": func(c *Config) {
			editKind(c, func(k *Kind) { k.Server.Command = []string{"/nonexistent/switchboard-no-such-binary"} })
		},
		"state dir": func(c *Config) { c.StateDir = "/proc/switchboard-cannot-write" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := testConfig(t)
			change(&cfg)
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			defer cancel()
			// A state folder that cannot be made fails at New, the others at Probe.
			srv, err := New(cfg, Options{})
			if err == nil {
				err = srv.Probe(ctx)
			}
			if err == nil {
				t.Fatal("New or Probe must fail")
			}
		})
	}
}

func TestFirstCallBindsWithTheSessionsDirectoryAndEnvironment(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	w := decode[testmcp.Whoami](t, e.tool(sid, "whoami"))
	dir := filepath.Join(e.cfg.StateDir, "projects", "p", "sessions", sid)
	work := filepath.Join(dir, "work")
	if w.Dir != work {
		t.Errorf("dir = %q, want %q", w.Dir, work)
	}
	want := map[string]string{
		"SWITCHBOARD_SESSION": sid, "SWITCHBOARD_PROJECT": "p", "SWITCHBOARD_CLIENT": "tester",
		"SWITCHBOARD_WORKDIR": work, "SWITCHBOARD_HOME": filepath.Join(dir, "home"), "SWITCHBOARD_EXTRA": "x",
		"SWITCHBOARD_SAMPLES": filepath.Join(e.cfg.StateDir, "projects", "p", "samples"),
	}
	if len(w.Env) != len(want) {
		t.Errorf("env = %v, want %v", w.Env, want)
	}
	for k, v := range want {
		if w.Env[k] != v {
			t.Errorf("%s = %q, want %q", k, w.Env[k], v)
		}
	}
	if w.Inits != 1 {
		t.Errorf("the server saw %d initialize calls, want 1", w.Inits)
	}
	if e.srv.session(sid).State() != StateBound {
		t.Error("the session must be bound")
	}
	if got := text(t, e.call(sid, "tools/call", `{"name":"echo","arguments":{"a":"<&>"}}`)); got != `{"a":"<&>"}` {
		t.Errorf("echo = %q", got)
	}
	if got := toolNames(t, e.call(sid, "tools/list", `{}`)); len(got) != 12 {
		t.Errorf("bound tools/list = %v", got)
	}
	if m := e.call(sid, "nothing/here", `{}`); m.Error == nil || m.Error.Code != jsonrpc.CodeMethodNotFound {
		t.Errorf("unknown method = %+v", m)
	}
}

func TestSessionsHaveTheirOwnServers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	a, b := e.open(), e.open()
	wa, wb := decode[testmcp.Whoami](t, e.tool(a, "whoami")), decode[testmcp.Whoami](t, e.tool(b, "whoami"))
	if wa.Dir == wb.Dir || wa.Env["SWITCHBOARD_SESSION"] != a || wb.Env["SWITCHBOARD_SESSION"] != b {
		t.Errorf("a = %+v, b = %+v", wa, wb)
	}
}

func TestBatchesAndNotifications(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	r := e.do(http.MethodPost, sid, `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"1.0","id":2,"method":"x"},{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{}}}]`)
	if r.status != http.StatusOK || len(r.msgs) != 3 || r.body[0] != '[' {
		t.Fatalf("batch: %d %s", r.status, r.body)
	}
	if string(r.msgs[0].ID) != "1" || r.msgs[1].Error == nil || string(r.msgs[1].ID) != "null" || string(r.msgs[2].ID) != "3" {
		t.Errorf("replies = %s", r.body)
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"none"}}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":7}`,
		`{"jsonrpc":"2.0","id":5,"result":{}}`,
	} {
		if r := e.do(http.MethodPost, sid, body); r.status != http.StatusAccepted || len(r.body) != 0 {
			t.Errorf("%s: %d %s", body, r.status, r.body)
		}
	}
	// Notifications before bind are dropped, and do not bind.
	other := e.open()
	if r := e.do(http.MethodPost, other, `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`); r.status != http.StatusAccepted {
		t.Errorf("before bind: %d", r.status)
	}
	if e.srv.session(other).State() != StateNew {
		t.Error("a notification must not bind")
	}
}

func TestHTTPErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MaxBody = 2000 })
	sid := e.open()
	cases := []struct {
		name    string
		method  string
		path    string
		sid     string
		body    string
		headers []string
		status  int
	}{
		{"unknown project", http.MethodPost, "/q/mcp", "", initBody, nil, http.StatusNotFound},
		{"no mcp suffix", http.MethodPost, "/p", "", initBody, nil, http.StatusNotFound},
		{"bad origin", http.MethodPost, "", "", initBody, []string{"Origin", "https://evil.example"}, http.StatusForbidden},
		{"allowed origin", http.MethodPost, "", "", initBody, []string{"Origin", "https://portal.example"}, http.StatusOK},
		{"bad version", http.MethodPost, "", sid, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, []string{HeaderVersion, "2024-11-05"}, http.StatusBadRequest},
		{"good version", http.MethodPost, "", sid, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, []string{HeaderVersion, "2025-03-26"}, http.StatusOK},
		{"method", http.MethodPut, "", sid, `{}`, nil, http.StatusMethodNotAllowed},
		{"content type", http.MethodPost, "", sid, `{}`, []string{"Content-Type", "text/plain"}, http.StatusUnsupportedMediaType},
		{"too large", http.MethodPost, "", sid, `{"jsonrpc":"2.0","method":"x","params":"` + strings.Repeat("a", 3000) + `"}`, nil, http.StatusRequestEntityTooLarge},
		{"not json", http.MethodPost, "", sid, `{`, nil, http.StatusBadRequest},
		{"no session", http.MethodPost, "", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil, http.StatusBadRequest},
		{"unknown session", http.MethodPost, "", "nope", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil, http.StatusNotFound},
		{"initialize in a batch", http.MethodPost, "", "", "[" + initBody + "]", nil, http.StatusBadRequest},
		{"initialize with a session", http.MethodPost, "", sid, initBody, nil, http.StatusBadRequest},
		{"initialize as a notification", http.MethodPost, "", "", `{"jsonrpc":"2.0","method":"initialize","params":{}}`, nil, http.StatusBadRequest},
		{"initialize without params", http.MethodPost, "", "", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, nil, http.StatusBadRequest},
		{"delete without session", http.MethodDelete, "", "", ``, nil, http.StatusBadRequest},
		{"delete unknown session", http.MethodDelete, "", "nope", ``, nil, http.StatusNotFound},
		{"get without accept", http.MethodGet, "", sid, ``, []string{"Accept", "application/json"}, http.StatusNotAcceptable},
		{"get unknown session", http.MethodGet, "", "nope", ``, []string{"Accept", "text/event-stream"}, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := *e
			c.t = t
			if tc.path != "" {
				c.url = e.http.URL + tc.path
			}
			if r := c.do(tc.method, tc.sid, tc.body, tc.headers...); r.status != tc.status {
				t.Errorf("status %d, want %d: %s", r.status, tc.status, r.body)
			}
		})
	}
	if r := e.do(http.MethodPut, sid, `{}`); r.header.Get("Allow") != "GET, POST, DELETE" {
		t.Errorf("Allow = %q", r.header.Get("Allow"))
	}
}

func TestSessionOfAnotherProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.Kinds["q"] = c.Kinds["p"]
	})
	sid := e.open()
	q := *e
	q.url = e.http.URL + "/q/mcp"
	if r := q.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); r.status != http.StatusNotFound {
		t.Errorf("status %d, want 404", r.status)
	}
}

// The handle names a session in commits, records and the portal, so it must not open the session. Only the secret
// id that initialize gave does.
func TestOnlyTheSecretIDOpensASession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.client = e.http.Client()
	secret := e.do(http.MethodPost, "", initBody).header.Get(HeaderSession)
	handle := handleOf(secret)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for _, sid := range []string{handle, handle + ".", handle + "." + strings.Repeat("A", 26), secret + "A", secret[:len(secret)-1]} {
		if r := e.do(http.MethodPost, sid, ping); r.status != http.StatusNotFound {
			t.Errorf("POST with %q = %d, want 404", sid, r.status)
		}
	}
	if r := e.do(http.MethodPost, secret, ping); r.status != http.StatusOK {
		t.Errorf("POST with the secret = %d %s", r.status, r.body)
	}
}

func TestInitializeTwice(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	r := e.do(http.MethodPost, sid, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if r.status != http.StatusOK {
		t.Fatal(r.status)
	}
	s := e.srv.session(sid)
	m := s.request(context.Background(), jsonrpc.Message{JSONRPC: jsonrpc.Version, ID: json.RawMessage(`1`), Method: "initialize"})
	if m.Error == nil || m.Error.Code != jsonrpc.CodeInvalidRequest {
		t.Errorf("second initialize = %+v", m)
	}
}

func TestSessionLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.MaxSessions = 1 }) })
	e.open()
	r := e.do(http.MethodPost, "", initBody)
	if r.status != http.StatusServiceUnavailable || r.msgs[0].Error.Code != CodeSessionLimit || string(r.msgs[0].ID) != "0" {
		t.Errorf("second session: %d %s", r.status, r.body)
	}
}

func TestDelete(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	dir := e.srv.session(sid).Dir()
	if r := e.do(http.MethodDelete, sid, ``); r.status != http.StatusNoContent {
		t.Fatalf("delete: %d", r.status)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the session directory is still there: %v", err)
	}
	if r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); r.status != http.StatusNotFound {
		t.Errorf("after delete: %d", r.status)
	}
}

func TestEndingSessionRefusesCalls(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.srv.session(sid)
	setState(s, StateEnding)
	if m := e.call(sid, "ping", `{}`); m.Error == nil || m.Error.Code != CodeSessionEnding {
		t.Errorf("ping = %+v", m)
	}
	if _, err := s.bind(context.Background()); err == nil {
		t.Error("bind of an ending session must fail")
	}
	s.end("again") // An ending session ends once.
	setState(s, StateNew)
}

func TestIdleSessionsEnd(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	idle, active := e.open(), e.open()
	e.tool(idle, "whoami")
	e.clock.Add(20 * time.Minute)
	e.call(active, "ping", `{}`)
	e.clock.Add(11 * time.Minute)
	e.srv.Reap()
	if e.srv.session(idle) != nil {
		t.Error("the idle session must end")
	}
	if e.srv.session(active) == nil {
		t.Fatal("the active session must stay")
	}
	// A running call is not idle, however long it runs.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.send(ctx, http.MethodPost, active, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`)
	}()
	s := e.srv.session(active)
	waitFor(t, "the slow call", func() bool { return inflight(s) == 1 })
	e.clock.Add(time.Hour)
	e.srv.Reap()
	if e.srv.session(active) == nil {
		t.Error("a session with a running call must stay")
	}
	cancel()
	<-done
	waitFor(t, "the call to end", func() bool {
		return s.idleFor(e.clock.Now()) == 0 && locked(&s.mu, func() bool { return s.running == 0 })
	})
	e.clock.Add(31 * time.Minute)
	e.srv.Reap()
	if e.srv.session(active) != nil {
		t.Error("the session must end once its call has ended and it is idle")
	}
}

func TestRunReaper(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.clock.Add(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.srv.RunReaper(ctx, time.Millisecond)
	}()
	waitFor(t, "the reaper", func() bool { return e.srv.session(sid) == nil })
	cancel()
	<-done
}

func TestShutdownEndsEverySession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	a, b := e.open(), e.open()
	e.tool(a, "whoami")
	e.srv.Shutdown()
	if e.srv.session(a) != nil || e.srv.session(b) != nil {
		t.Error("sessions remain after Shutdown")
	}
}
