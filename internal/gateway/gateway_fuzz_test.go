package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// FuzzPost sends any body to a session whose server has stopped, so no process starts. The gateway must not panic,
// must answer with a known status, and must give JSON when it says JSON.
func FuzzPost(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`[{"jsonrpc":"2.0","id":1,"method":"tools/list"},{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}]`,
		`{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"workspace_status"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whoami"}}`,
		`{"jsonrpc":"2.0","id":3,"result":{}}`,
		initBody, `[]`, `{`, ``,
	} {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}
	cfg := Config{Listen: "x", StateDir: f.TempDir(), Kinds: map[string]Kind{"p": {Server: ServerCommand{Command: []string{"/nonexistent"}}, MaxSessions: 1 << 30}}}
	if err := cfg.complete(); err != nil {
		f.Fatal(err)
	}
	srv := mustNew(f, cfg, Options{})
	sess := newSession(srv, srv.projects["p"], "fuzz", "fuzzer", SupportedVersions[0], []byte(`{}`))
	sess.state = StateBroken
	srv.sessions[sess.id] = sess
	known := []int{http.StatusOK, http.StatusAccepted, http.StatusBadRequest, http.StatusNotFound}
	f.Fuzz(func(t *testing.T, body []byte, withSession bool) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/p/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if withSession {
			req.Header.Set(HeaderSession, sess.id)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if !slices.Contains(known, w.Code) {
			t.Fatalf("status %d for %q", w.Code, body)
		}
		if w.Header().Get("Content-Type") == "application/json" && !json.Valid(w.Body.Bytes()) {
			t.Fatalf("reply is not JSON: %q", w.Body.Bytes())
		}
		// A body with an initialize makes a session: drop it, so the fuzzer does not fill memory.
		for _, s := range srv.all() {
			if s != sess {
				srv.remove(s.id)
			}
		}
	})
}
