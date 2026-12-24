package portal

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

func TestViews(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("browser", "")
	resp := e.do(http.MethodGet, "/local/views", nil, nil)
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "; frame-src https://edge.example") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP = %q", csp)
	}
	contains(t, resp.Body, `href="/local/views"`, `href="/local/views/browser"`, ">vnc<", ">1<")
	page := e.get("/local/views/browser", http.StatusOK)
	contains(t, page, `<iframe id="display" class="display" src="https://edge.example/novnc/vnc.html?path=browser"`, `data-focus="display"`, ">Keyboard<", "Open in new tab", `href="/local/sessions/`+sid+`"`)
	contains(t, e.get("/local/sessions/"+sid, http.StatusOK), `href="/local/views/browser"`)
	e.get("/local/views/notes", http.StatusNotFound)
}

func TestNoViews(t *testing.T) {
	t.Parallel()
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"]},"kinds":{"k":{"server":{"command":["/bin/k"]}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := frameSources(cfg); len(got) != 0 {
		t.Errorf("frameSources = %q", got)
	}
	e := newEnv(t)
	sid := e.mcp.Open("notes", "")
	if strings.Contains(e.get("/local/sessions/"+sid, http.StatusOK), "/views/") {
		t.Error("a kind without a view has no View button")
	}
}
