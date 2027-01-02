package edge

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// FuzzPost sends any body, version and tool name to an edge whose server is down. The edge must not panic, must answer
// with a known status, and must give one JSON-RPC message when it says JSON.
func FuzzPost(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"a_b","arguments":{"c":1}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `[]`, `{`, ``,
	} {
		f.Add([]byte(s), "", "")
		f.Add([]byte(s), "2026-07-28", "=?base64?YV9i?=")
	}
	cfg, err := ParseConfig([]byte(`{"listeners":{"mcp":{"address":"systemd"}},"servers":{"a":{"url":"http://127.0.0.1:1/"},"b":{"url":"http://127.0.0.1:1/"}},"paths":{"/x":{"servers":["a","b"]}}}`))
	if err != nil {
		f.Fatal(err)
	}
	h := New(cfg, Options{}).Handler(Listener{Client: "fuzz"})
	known := []int{http.StatusOK, http.StatusAccepted, http.StatusBadRequest, http.StatusNotFound}
	f.Fuzz(func(t *testing.T, body []byte, version, name string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/x", bytes.NewReader(body))
		var m jsonrpc.Message
		if version != "" {
			_ = json.Unmarshal(body, &m)
			req.Header[headerVersion], req.Header[headerMethod], req.Header[headerName] = []string{version}, []string{m.Method}, []string{name}
		}
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if !slices.Contains(known, rec.Code) {
			t.Errorf("status %d", rec.Code)
		}
		if rec.Header().Get("Content-Type") == "application/json" {
			if msgs, batch, err := jsonrpc.Parse(rec.Body.Bytes()); err != nil || batch || (msgs[0].Error == nil) == (msgs[0].Result == nil) {
				t.Errorf("the answer is %s", rec.Body.String())
			}
		}
	})
}

// FuzzReadEvents reads any event stream. An answer that it finds must be the one to the request.
func FuzzReadEvents(f *testing.F) {
	f.Add("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
	f.Add(": x\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata: \"id\":1,\"result\":{}}\r\n\r\n")
	f.Add("data: 1\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}\n\n")
	f.Fuzz(func(t *testing.T, stream string) {
		m, err := readEvents(strings.NewReader(stream), json.RawMessage("1"))

		if err == nil && (m.Kind() != jsonrpc.Response || jsonrpc.IDKey(m.ID) != "n:1") {
			t.Errorf("the answer is %+v", m)
		}
	})
}
