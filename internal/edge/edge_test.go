package edge_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/edge"
	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// twoServers is an edge with the servers time and web at /lab/mcp, and time alone at /time/mcp. web denies read.
func twoServers(t *testing.T, opt edge.Options, clock, web *upstream, pathExtra string) *testEdge {
	t.Helper()
	return newEdge(t, opt, fmt.Sprintf(`{%s,
		"servers":{"time":{"url":%q},"web":{"url":%q,"deny":["read"]}},
		"paths":{"/lab/mcp":{"servers":["time","web"]%s},"/time/mcp":{"servers":["time"]}}}`,
		oneMCP, clock.start(t), web.start(t), pathExtra))
}

func TestAPathJoinsTheToolsOfItsServersAndHidesTheDenied(t *testing.T) {
	t.Parallel()
	e := twoServers(t, edge.Options{}, &upstream{tools: []string{"now", "zone_of"}}, &upstream{tools: []string{"search", "read"}}, "")

	joined, single := e.post("/lab/mcp", listBody), e.post("/time/mcp", listBody)

	if got := joined.toolNames(t); got != "time_now time_zone_of web_search" {
		t.Errorf("the joined tools are %q", got)
	}
	if got := single.toolNames(t); got != "now zone_of" {
		t.Errorf("the tools of one server are %q", got)
	}
	if !strings.Contains(joined.body, `"description":"does search"`) || !strings.Contains(joined.body, `"inputSchema"`) {
		t.Errorf("a tool lost its fields: %s", joined.body)
	}
}

func TestACallReachesItsServerWithItsOwnName(t *testing.T) {
	t.Parallel()
	for _, events := range []bool{false, true} {
		clock := &upstream{tools: []string{"zone_of"}, events: events}
		e := twoServers(t, edge.Options{}, clock, &upstream{}, "")

		joined := e.post("/lab/mcp", callBody("time_zone_of", `{"city":"Bern"}`), "Authorization", "Bearer secret", "X-Other", "x")
		single := e.post("/time/mcp", callBody("zone_of", `{}`))

		if joined.status != http.StatusOK || string(joined.msg.ID) != `"c1"` || !strings.Contains(joined.body, `zone_of {\"city\":\"Bern\"}`) {
			t.Errorf("events %v: the call gave %d %s", events, joined.status, joined.body)
		}
		if !strings.Contains(single.body, "zone_of {}") {
			t.Errorf("events %v: the call at the server's own path gave %s", events, single.body)
		}
		for _, h := range clock.headers {
			if h.Get("Authorization") != "" || h.Get("X-Other") != "" || h.Get("X-Mcp-Client") != "" {
				t.Errorf("a header of the client reached the server: %v", h)
			}
		}
	}
}

func TestADeniedToolAndAnUnknownServerGetTheSameAnswer(t *testing.T) {
	t.Parallel()
	web := &upstream{tools: []string{"search", "read"}}
	e := twoServers(t, edge.Options{}, &upstream{}, web, "")

	denied, unknown := e.post("/lab/mcp", callBody("web_read", `{}`)), e.post("/lab/mcp", callBody("nope", `{}`))

	if denied.msg.Error == nil || denied.msg.Error.Code != jsonrpc.CodeInvalidParams || denied.body != unknown.body {
		t.Errorf("denied gave %s, unknown gave %s", denied.body, unknown.body)
	}
	if len(web.got("tools/call")) != 0 {
		t.Error("the denied call reached the server")
	}
}

func TestAllClientsShareOneSession(t *testing.T) {
	t.Parallel()
	clock := &upstream{tools: []string{"now"}}
	e := twoServers(t, edge.Options{}, clock, &upstream{}, "")

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			arg := fmt.Sprintf(`{"n":%d}`, i)
			r := e.post("/time/mcp", callBody("now", arg), "X-MCP-Client", fmt.Sprintf("client-%d", i))
			if want := fmt.Sprintf(`{\"n\":%d}`, i); !strings.Contains(r.body, want) {
				t.Errorf("call %d gave %s", i, r.body)
			}
		})
	}
	wg.Wait()

	if n := len(clock.got("initialize")); n != 1 {
		t.Errorf("the server got %d handshakes, want 1", n)
	}
}

func TestACallAfterAServerRestartOpensANewSession(t *testing.T) {
	t.Parallel()
	clock := &upstream{tools: []string{"now"}}
	e := twoServers(t, edge.Options{}, clock, &upstream{}, "")
	e.post("/time/mcp", callBody("now", `{}`))
	clock.restart()

	r := e.post("/time/mcp", callBody("now", `{"again":true}`))

	if !strings.Contains(r.body, "again") || len(clock.got("initialize")) != 2 {
		t.Errorf("the call gave %s after %d handshakes", r.body, len(clock.got("initialize")))
	}
}

func TestAServerWithoutSessionsWorks(t *testing.T) {
	t.Parallel()
	e := twoServers(t, edge.Options{}, &upstream{tools: []string{"now"}, noSessions: true}, &upstream{}, "")

	r := e.post("/time/mcp", callBody("now", `{"a":1}`))

	if r.status != http.StatusOK || !strings.Contains(r.body, `{\"a\":1}`) {
		t.Errorf("the call gave %d %s", r.status, r.body)
	}
}

// downURL is an address where nothing listens.
const downURL = "http://127.0.0.1:1/mcp"

func TestAServerThatIsDownIsLeftOut(t *testing.T) {
	t.Parallel()
	clock := &upstream{tools: []string{"now"}, instructions: "Ask for the time."}
	e := newEdge(t, edge.Options{}, fmt.Sprintf(`{%s,"servers":{"time":{"url":%q},"down":{"url":%q}},
		"paths":{"/lab/mcp":{"servers":["down","time"]},"/down/mcp":{"servers":["down"]}}}`, oneMCP, clock.start(t), downURL))

	list := e.post("/lab/mcp", listBody)
	call := e.post("/lab/mcp", callBody("down_x", `{}`))
	alone := e.post("/down/mcp", listBody)
	hello := e.post("/lab/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)

	if got := list.toolNames(t); got != "time_now" {
		t.Errorf("the tools are %q", got)
	}
	if call.msg.Error == nil || !strings.Contains(call.msg.Error.Message, "server down gave no answer") || strings.Contains(call.body, "127.0.0.1") {
		t.Errorf("the call gave %s", call.body)
	}
	if alone.msg.Error == nil || alone.msg.Error.Code != jsonrpc.CodeInternalError {
		t.Errorf("the list with no server gave %s", alone.body)
	}
	if !strings.Contains(hello.body, "# time\\n\\nAsk for the time.") {
		t.Errorf("initialize gave %s", hello.body)
	}
	if m := e.scrape(); !strings.Contains(m, `switchboard_edge_server_up{server="down"} 0`) || !strings.Contains(m, `switchboard_edge_server_up{server="time"} 1`) {
		t.Errorf("the metrics do not say which server is up:\n%s", m)
	}
}

func TestTheHandshakeOfThe2025Versions(t *testing.T) {
	t.Parallel()
	e := twoServers(t, edge.Options{}, &upstream{instructions: "Use UTC."}, &upstream{}, "")
	for asked, want := range map[string]string{"2025-06-18": "2025-06-18", "2025-11-25": "2025-11-25", "2024-11-05": "2025-11-25", "2099-01-01": "2025-11-25"} {
		r := e.post("/time/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`"}}`)

		var res struct {
			ProtocolVersion string                     `json:"protocolVersion"`
			Capabilities    map[string]json.RawMessage `json:"capabilities"`
			Instructions    string                     `json:"instructions"`
		}
		if err := json.Unmarshal(r.msg.Result, &res); err != nil {
			t.Fatalf("initialize gave %s", r.body)
		}
		if res.ProtocolVersion != want || res.Instructions != "Use UTC." || len(res.Capabilities) != 1 || res.Capabilities["tools"] == nil {
			t.Errorf("%s: initialize gave %s", asked, r.body)
		}
		if r.header.Get("Mcp-Session-Id") != "" {
			t.Error("the client got a session id")
		}
	}
}

// modern makes a request of version 2026-07-28 with its headers.
func modern(method, params string, more ...string) (body string, headers []string) {
	if params != "" {
		params += ","
	}
	body = `{"jsonrpc":"2.0","id":3,"method":"` + method + `","params":{` + params +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	return body, append([]string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", method}, more...)
}

func TestARequestWithoutAHandshakeGetsACompleteResult(t *testing.T) {
	t.Parallel()
	e := twoServers(t, edge.Options{}, &upstream{tools: []string{"now"}, instructions: "Use UTC."}, &upstream{}, "")
	for method, tc := range map[string]struct {
		params string
		more   []string
		want   []string
	}{
		"server/discover": {"", nil, []string{`"supportedVersions":["2026-07-28","2025-11-25","2025-06-18"]`, `"instructions":"Use UTC."`, `"ttlMs":0`, `"cacheScope":"private"`}},
		"tools/list":      {"", nil, []string{`"name":"now"`, `"ttlMs":0`, `"cacheScope":"private"`}},
		"tools/call":      {`"name":"now","arguments":{"a":1}`, []string{"Mcp-Name", "=?base64?bm93?="}, []string{`now {\"a\":1}`}},
	} {
		body, headers := modern(method, tc.params, tc.more...)

		r := e.post("/time/mcp", body, headers...)

		for _, want := range append(tc.want, `"resultType":"complete"`, `"io.modelcontextprotocol/serverInfo":{"name":"switchboard-edge","version":"1.2.3"}`) {
			if r.status != http.StatusOK || !strings.Contains(r.body, want) {
				t.Errorf("%s gave %d %s, want %s", method, r.status, r.body, want)
			}
		}
	}
}

func TestAWrongRequestIsRefused(t *testing.T) {
	t.Parallel()
	e := twoServers(t, edge.Options{}, &upstream{tools: []string{"now"}}, &upstream{}, "")
	list, listHeaders := modern("tools/list", "")
	call, callHeaders := modern("tools/call", `"name":"now"`, "Mcp-Name", "other")
	ping, pingHeaders := modern("ping", "")
	for name, tc := range map[string]struct {
		body    string
		headers []string
		status  int
		code    int
	}{
		"not JSON":                     {"{", nil, 400, jsonrpc.CodeParseError},
		"a batch":                      {"[" + listBody + "]", nil, 400, jsonrpc.CodeInvalidRequest},
		"not JSON-RPC":                 {`{"id":1}`, nil, 400, jsonrpc.CodeInvalidRequest},
		"an unknown method":            {`{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`, nil, 200, jsonrpc.CodeMethodNotFound},
		"ping of the new version":      {ping, pingHeaders, 404, jsonrpc.CodeMethodNotFound},
		"discover of an old version":   {`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, nil, 200, jsonrpc.CodeMethodNotFound},
		"an unknown version":           {listBody, []string{"MCP-Protocol-Version", "2099-01-01"}, 400, -32022},
		"no version header":            {list, []string{"Mcp-Method", "tools/list"}, 400, -32020},
		"no version in the body":       {listBody, listHeaders, 400, -32020},
		"another method in the header": {list, []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "tools/call"}, 400, -32020},
		"another tool in the header":   {call, callHeaders, 400, -32020},
		"no capabilities": {
			`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
			listHeaders, 400, jsonrpc.CodeInvalidParams,
		},
		"a version that is no string": {
			`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":1}}}`,
			listHeaders, 400, jsonrpc.CodeInvalidParams,
		},
		"params that are no object":     {`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":[1]}`, nil, 400, jsonrpc.CodeInvalidParams},
		"a call without a name":         {`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, nil, 200, jsonrpc.CodeInvalidParams},
		"a handshake without params":    {`{"jsonrpc":"2.0","id":1,"method":"initialize"}`, nil, 200, jsonrpc.CodeInvalidParams},
		"a handshake with other params": {`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, nil, 200, jsonrpc.CodeInvalidParams},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := e.post("/time/mcp", tc.body, tc.headers...)

			if r.status != tc.status || r.msg.Error == nil || r.msg.Error.Code != tc.code {
				t.Errorf("got %d %s, want %d with code %d", r.status, r.body, tc.status, tc.code)
			}
			if tc.code == -32022 && !strings.Contains(r.body, `"supported":["2026-07-28"`) {
				t.Errorf("the answer %s does not name the versions", r.body)
			}
		})
	}
}

func TestTheHTTPRules(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edge.Options{}, fmt.Sprintf(`{%s,"allowedOrigins":["https://ok.example"],"servers":{"time":{"url":%q}},
		"paths":{"/time/mcp":{"servers":["time"]}}}`, oneMCP, (&upstream{}).start(t)))
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for name, tc := range map[string]struct {
		method, path, body string
		headers            []string
		status             int
	}{
		"another path":           {http.MethodPost, "/other/mcp", ping, nil, 404},
		"a stream":               {http.MethodGet, "/time/mcp", "", nil, 405},
		"the end of a session":   {http.MethodDelete, "/time/mcp", "", nil, 405},
		"no client name":         {http.MethodPost, "/time/mcp", ping, []string{"X-MCP-Client", ""}, 403},
		"another origin":         {http.MethodPost, "/time/mcp", ping, []string{"Origin", "https://evil.example"}, 403},
		"an allowed origin":      {http.MethodPost, "/time/mcp", ping, []string{"Origin", "https://ok.example"}, 200},
		"a notification":         {http.MethodPost, "/time/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil, 202},
		"a body that is too big": {http.MethodPost, "/time/mcp", strings.Repeat(" ", 4<<20) + ping, nil, 413},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := e.do(tc.method, tc.path, tc.body, tc.headers...)

			if r.status != tc.status {
				t.Errorf("got %d %s, want %d", r.status, r.body, tc.status)
			}
		})
	}
}

func TestEachClientHasItsOwnLimitOnAPath(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := twoServers(t, edge.Options{Now: clock}, &upstream{}, &upstream{}, `,"requestsPerMinute":2`)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	limited := func(r reply) bool { return r.msg.Error != nil && r.msg.Error.Code == -32000 }

	first, second, third := e.post("/lab/mcp", ping), e.post("/lab/mcp", ping), e.post("/lab/mcp", ping)
	bob, otherPath := e.post("/lab/mcp", ping, "X-MCP-Client", "bob"), e.post("/time/mcp", ping)
	mu.Lock()
	now = now.Add(30 * time.Second)
	mu.Unlock()
	later, latest := e.post("/lab/mcp", ping), e.post("/lab/mcp", ping)

	if limited(first) || limited(second) || !limited(third) || !strings.Contains(third.body, "Try again in 31 s") {
		t.Errorf("alice got %s, %s, %s", first.body, second.body, third.body)
	}
	if limited(bob) || limited(otherPath) {
		t.Errorf("the limit reached bob (%s) or another path (%s)", bob.body, otherPath.body)
	}
	if limited(later) || !limited(latest) {
		t.Errorf("after 30 s alice got %s, then %s", later.body, latest.body)
	}
	if m := e.scrape(); !strings.Contains(m, `switchboard_edge_refusals_total{path="/lab/mcp",client="alice",reason="rate-limit"} 2`) {
		t.Errorf("the metrics do not count the refusals:\n%s", m)
	}
}

func TestManyClientsDoNotResetALimit(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	e := twoServers(t, edge.Options{Now: func() time.Time { return now }}, &upstream{}, &upstream{}, `,"requestsPerMinute":1`)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	e.post("/lab/mcp", ping)

	// More clients than the limiter keeps without a look for full buckets.
	for i := range 1100 {
		e.post("/lab/mcp", ping, "X-MCP-Client", fmt.Sprintf("client-%d", i))
	}
	r := e.post("/lab/mcp", ping)

	if r.msg.Error == nil || !strings.Contains(r.body, "Try again in 61 s") {
		t.Errorf("alice got %s", r.body)
	}
}

func TestTheHistogramOfTheCallTimes(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	took := make(chan time.Duration, 2)
	clock := &upstream{tools: []string{"now"}, call: func(*http.Request, string, json.RawMessage) string {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(<-took)
		return `{"content":[]}`
	}}
	e := twoServers(t, edge.Options{Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }}, clock, &upstream{}, "")
	took <- 500 * time.Millisecond
	took <- 2 * time.Second

	e.post("/lab/mcp", callBody("time_now", `{}`))
	e.post("/lab/mcp", callBody("time_now", `{}`))

	m := e.scrape()
	for _, want := range []string{
		`_bucket{path="/lab/mcp",le="0.25"} 0`, `_bucket{path="/lab/mcp",le="0.5"} 1`, `_bucket{path="/lab/mcp",le="1"} 1`,
		`_bucket{path="/lab/mcp",le="2.5"} 2`, `_sum{path="/lab/mcp"} 2.5`, `_count{path="/lab/mcp"} 2`,
	} {
		if !strings.Contains(m, "switchboard_edge_call_seconds"+want+"\n") {
			t.Errorf("the metrics do not have %s:\n%s", want, m)
		}
	}
}

func TestTheCallLogAndTheMetricsOfACall(t *testing.T) {
	t.Parallel()
	clock := &upstream{tools: []string{"now"}, call: func(_ *http.Request, tool string, _ json.RawMessage) string {
		return fmt.Sprintf(`{"content":[],"isError":%v}`, tool != "now")
	}}
	e := twoServers(t, edge.Options{}, clock, &upstream{}, "")

	e.post("/lab/mcp", callBody("time_now", `{"zone":"UTC"}`), "X-Switchboard-Scope", "lab", "X-Switchboard-User", "u-1")
	e.post("/lab/mcp", callBody("time_other", `{}`))
	e.post("/lab/mcp", callBody("web_read", `{}`))

	calls := e.log.calls(t)
	if len(calls) != 3 {
		t.Fatalf("%d lines in the call log, want 3", len(calls))
	}
	for key, want := range map[string]any{
		"client": "alice", "scope": "lab", "user": "u-1", "path": "/lab/mcp", "server": "time", "tool": "now", "result": "ok",
		"arguments": `{"zone":"UTC"}`, "argumentsSize": 14.0, "output": `{"content":[],"isError":false}`, "size": 30.0,
	} {
		if calls[0][key] != want {
			t.Errorf("%s = %v, want %v", key, calls[0][key], want)
		}
	}
	if calls[1]["result"] != "error" || calls[2]["result"] != "refused" {
		t.Errorf("the results are %v and %v", calls[1]["result"], calls[2]["result"])
	}
	m := e.scrape()
	for _, want := range []string{
		`switchboard_edge_calls_total{path="/lab/mcp",server="time",tool="now",client="alice",result="ok"} 1`,
		`switchboard_edge_calls_total{path="/lab/mcp",server="time",tool="_OTHER",client="alice",result="error"} 1`,
		`switchboard_edge_refusals_total{path="/lab/mcp",client="alice",reason="tool"} 1`,
		`switchboard_edge_call_seconds_count{path="/lab/mcp"} 3`,
		`switchboard_edge_call_seconds_bucket{path="/lab/mcp",le="+Inf"} 3`,
	} {
		if !strings.Contains(m, want+"\n") {
			t.Errorf("the metrics do not have %s:\n%s", want, m)
		}
	}
}

func TestTheCallLogIsBoundedAndCanLeaveOutTheContent(t *testing.T) {
	t.Parallel()
	big := strings.Repeat(`"`, 100<<10)
	encoded, _ := json.Marshal(big)
	for mode, lines := range map[string]int{"full": 1, "no-arguments": 1, "off": 0} {
		clock := &upstream{tools: []string{"now"}, call: func(*http.Request, string, json.RawMessage) string { return `{"text":` + string(encoded) + `}` }}
		e := newEdge(t, edge.Options{}, fmt.Sprintf(`{%s,"callLog":%q,"servers":{"time":{"url":%q}},"paths":{"/time/mcp":{"servers":["time"]}}}`,
			oneMCP, mode, clock.start(t)))

		r := e.post("/time/mcp", callBody("now", `{"a":`+string(encoded)+`}`))

		calls := e.log.calls(t)
		if len(calls) != lines || !strings.Contains(r.body, string(encoded)) {
			t.Fatalf("%s: %d lines, and an answer of %d bytes", mode, len(calls), len(r.body))
		}
		if e.log.b.Len() > 48<<10 {
			t.Errorf("%s: the log has %d bytes, more than one line of the journal", mode, e.log.b.Len())
		}
		if lines == 1 && (calls[0]["arguments"] != nil || calls[0]["output"] != nil) != (mode == "full") {
			t.Errorf("%s: the line is %v", mode, calls[0])
		}
	}
}

func TestACallThatTakesTooLongEndsAndIsCancelled(t *testing.T) {
	t.Parallel()
	clock := &upstream{tools: []string{"now"}, call: func(r *http.Request, _ string, _ json.RawMessage) string {
		<-r.Context().Done()
		return `{}`
	}}
	e := twoServers(t, edge.Options{}, clock, &upstream{}, `,"timeout":"1s"`)

	r := e.post("/lab/mcp", callBody("time_now", `{}`))

	if r.msg.Error == nil || r.msg.Error.Message != "the server time gave no answer in 1s" {
		t.Errorf("the call gave %s", r.body)
	}
	waitFor(t, func() bool { return len(clock.got("notifications/cancelled")) == 1 })
	if got, want := string(clock.got("notifications/cancelled")[0].Params), `{"requestId":`+string(clock.got("tools/call")[0].ID)+`}`; got != want {
		t.Errorf("the cancel has %s, want %s", got, want)
	}
}

func TestAClientThatGoesAwayEndsItsCall(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	clock := &upstream{tools: []string{"now"}, call: func(r *http.Request, _ string, _ json.RawMessage) string {
		close(started)
		<-r.Context().Done()
		return `{}`
	}}
	e := twoServers(t, edge.Options{}, clock, &upstream{}, "")
	ctx, leave := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/time/mcp", strings.NewReader(callBody("now", `{}`)))
	req.Header.Set("X-Mcp-Client", "alice")
	go func() { <-started; leave() }()

	resp, err := http.DefaultClient.Do(req)

	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("the call gave an answer")
	}
	waitFor(t, func() bool { return len(clock.got("notifications/cancelled")) == 1 && len(e.log.calls(t)) == 1 })
	if got := e.log.calls(t)[0]["result"]; got != "cancelled" {
		t.Errorf("the log says %v", got)
	}
	if m := e.scrape(); !strings.Contains(m, `switchboard_edge_server_up{server="time"} 1`) {
		t.Errorf("a client that went away made the server count as down:\n%s", m)
	}
}

// waitFor waits until cond holds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(10 * time.Second)
	for !cond() {
		select {
		case <-tick.C:
		case <-timeout:
			t.Fatal("the condition did not come true in 10 s")
		}
	}
}
