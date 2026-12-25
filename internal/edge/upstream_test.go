package edge_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/edge"
	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// scripted is a server whose answer to one method a test chooses. The rest is as upstream.
func scripted(t *testing.T, method string, answer func(w http.ResponseWriter, id string, m jsonrpc.Message)) *testEdge {
	t.Helper()
	normal := &upstream{tools: []string{"now"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m jsonrpc.Message
		_ = json.Unmarshal(body, &m)
		if m.Method == method {
			answer(w, string(m.ID), m)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		normal.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return newEdge(t, edge.Options{}, fmt.Sprintf(`{%s,"servers":{"time":{"url":%q}},"paths":{"/time/mcp":{"servers":["time"]}}}`, oneMCP, srv.URL))
}

func send(contentType, format string) func(http.ResponseWriter, string, jsonrpc.Message) {
	return func(w http.ResponseWriter, id string, _ jsonrpc.Message) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, strings.ReplaceAll(format, "ID", id))
	}
}

func TestABadAnswerOfAServerIsAnErrorForTheClient(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]func(http.ResponseWriter, string, jsonrpc.Message){
		"another id":              send("application/json", `{"jsonrpc":"2.0","id":999,"result":{}}`),
		"not JSON":                send("application/json", `oops`),
		"HTML":                    send("text/html", `<html>`),
		"a stream with no answer": send("text/event-stream", "data: {\"jsonrpc\":\"2.0\",\"method\":\"x\"}\n\n"),
		"a stream that is cut":    send("text/event-stream", `data: {"jsonrpc":"2.0","id":ID,"result":{}}`),
		"a redirect": func(w http.ResponseWriter, _ string, _ jsonrpc.Message) {
			w.Header().Set("Location", "http://192.0.2.1/")
			w.WriteHeader(http.StatusTemporaryRedirect)
		},
		"an HTTP error":                func(w http.ResponseWriter, _ string, _ jsonrpc.Message) { w.WriteHeader(http.StatusBadGateway) },
		"a session that is never good": func(w http.ResponseWriter, _ string, _ jsonrpc.Message) { w.WriteHeader(http.StatusNotFound) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := scripted(t, "tools/call", answer)

			r := e.post("/time/mcp", callBody("now", `{}`))

			if r.msg.Error == nil || r.msg.Error.Message != "the server time gave no answer" {
				t.Errorf("the call gave %s", r.body)
			}
			if calls := e.log.calls(t); len(calls) != 1 || calls[0]["result"] != "failed" || calls[0]["detail"] == "" {
				t.Errorf("the call log has %v", calls)
			}
		})
	}
}

func TestAnErrorOfAServerPassesOn(t *testing.T) {
	t.Parallel()
	e := scripted(t, "tools/call", send("application/json", `{"jsonrpc":"2.0","id":ID,"error":{"code":-32602,"message":"bad zone","data":{"zone":"x"}}}`))

	r := e.post("/time/mcp", callBody("now", `{}`))

	if string(r.msg.ID) != `"c1"` || r.msg.Error == nil || r.msg.Error.Message != "bad zone" || string(r.msg.Error.Data) != `{"zone":"x"}` {
		t.Errorf("the call gave %s", r.body)
	}
}

func TestAnEventOfSeveralLinesIsOneMessage(t *testing.T) {
	t.Parallel()
	e := scripted(t, "tools/call", send("text/event-stream; charset=utf-8", ": hello\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata:\"id\":ID,\"result\":{\"ok\":1}}\r\n\r\n"))

	r := e.post("/time/mcp", callBody("now", `{}`))

	if string(r.msg.Result) != `{"ok":1}` {
		t.Errorf("the call gave %s", r.body)
	}
}

func TestAListOfSeveralPagesIsRead(t *testing.T) {
	t.Parallel()
	e := scripted(t, "tools/list", func(w http.ResponseWriter, id string, m jsonrpc.Message) {
		page := `{"tools":[{"name":"a"},{"name":"b"}],"nextCursor":"two"}`
		if strings.Contains(string(m.Params), "two") {
			page = `{"tools":[{"name":"b"},{"title":"no name"},{"name":"c"}]}`
		}
		send("application/json", `{"jsonrpc":"2.0","id":ID,"result":`+page+`}`)(w, id, m)
	})

	r := e.post("/time/mcp", listBody)

	if got := r.toolNames(t); got != "a b c" {
		t.Errorf("the tools are %q", got)
	}
}

func TestAServerWhoseListOrHandshakeFailsHasNoAnswer(t *testing.T) {
	t.Parallel()
	refuse := `{"jsonrpc":"2.0","id":ID,"error":{"code":1,"message":"no"}}`
	for name, tc := range map[string]struct{ method, answer string }{
		"a list with no end":          {"tools/list", `{"jsonrpc":"2.0","id":ID,"result":{"tools":[],"nextCursor":"x"}}`},
		"a list of another shape":     {"tools/list", `{"jsonrpc":"2.0","id":ID,"result":{"tools":1}}`},
		"a list that is refused":      {"tools/list", refuse},
		"a handshake of no shape":     {"initialize", `{"jsonrpc":"2.0","id":ID,"result":1}`},
		"a handshake that is refused": {"initialize", refuse},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := scripted(t, tc.method, send("application/json", tc.answer))

			r := e.post("/time/mcp", listBody)

			if r.msg.Error == nil || r.msg.Error.Code != jsonrpc.CodeInternalError {
				t.Errorf("the list gave %s", r.body)
			}
		})
	}
}

func TestAModernCallOfAServerThatGivesNoObjectFails(t *testing.T) {
	t.Parallel()
	for _, result := range []string{"[1]", "null"} {
		e := scripted(t, "tools/call", send("application/json", `{"jsonrpc":"2.0","id":ID,"result":`+result+`}`))
		body, headers := modern("tools/call", `"name":"now"`, "Mcp-Name", "now")

		r := e.post("/time/mcp", body, headers...)

		if r.msg.Error == nil {
			t.Errorf("the result %s gave %s", result, r.body)
		}
	}
}

func TestAServerWithoutSessionsIsNotOpenedAgainAfterAnError(t *testing.T) {
	t.Parallel()
	u := &upstream{noSessions: true, tools: []string{"now"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "tools/call") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		u.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	e := newEdge(t, edge.Options{}, fmt.Sprintf(`{%s,"servers":{"time":{"url":%q}},"paths":{"/time/mcp":{"servers":["time"]}}}`, oneMCP, srv.URL))

	r := e.post("/time/mcp", callBody("now", `{}`))

	if opened := len(u.got("initialize")); r.msg.Error == nil || opened != 1 {
		t.Errorf("the call gave %s after %d handshakes, want an error after 1", r.body, opened)
	}
}
