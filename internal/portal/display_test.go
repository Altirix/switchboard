package portal

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// newViewEnv makes a portal for the kinds of kindsJSON, whose servers and sidecars run. Its state folder has a
// short path, as a socket path must be short.
func newViewEnv(t *testing.T, kindsJSON string) *env {
	t.Helper()
	state, err := os.MkdirTemp("", "sbv") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",
		"portal":{"listen":"z","trustedProxies":["127.0.0.1","::1/128"]},"kinds":` + kindsJSON + `}`))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := New(srv, cfg, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(p)
	mcpSrv := httptest.NewServer(srv)
	t.Cleanup(func() {
		web.Close()
		mcpSrv.Close()
		srv.Shutdown()
	})
	return &env{t: t, cfg: cfg, srv: srv, portal: p, web: web, mcp: &mcptest.Client{T: t, Base: mcpSrv.URL, HTTP: mcpSrv.Client()}, state: state, user: "owner"}
}

// server is a kind's server: the fake MCP server of this test binary.
func server() string {
	return `"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}}`
}

// screenKind is a kind whose sessions each have a display in the sidecar "display".
func screenKind() string {
	return `"screen":{"capabilities":["sidecars","view"],` + server() + `,
		"sidecars":{"display":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"` + testmcp.ModeDisplay + `","` +
		testmcp.SocketVar + `":"{sidecar.display.socket}"}}},
		"view":{"type":"vnc","sidecar":"display"}}`
}

// boundScreen opens a session of the kind screen, and starts its server and sidecar with a call.
func boundScreen(e *env) string {
	e.t.Helper()
	sid := e.mcp.Open("screen", "")
	e.mcp.OK("screen", sid, "echo", `{"text":"hi"}`)
	return sid
}

func TestViewURLWithTheSessionGivesEachSessionItsDisplay(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{"browser":{"capabilities":["view"],`+server()+`,
		"view":{"type":"vnc","url":"https://edge.example/novnc/vnc.html?path=vnc/{project}/{session}"}}}`)
	sid := e.mcp.Open("browser", "")

	page := e.get("/local/views/browser/"+sid, http.StatusOK)

	contains(t, page, `<iframe class="display" src="https://edge.example/novnc/vnc.html?path=vnc/browser/`+sid+`"`, `href="/local/sessions/`+sid+`"`)
}

func TestViewsPageLinksToTheDisplayOfEachLiveSession(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{"browser":{"capabilities":["view"],`+server()+`,
		"view":{"type":"vnc","url":"https://edge.example/novnc/vnc.html?path={session}"}}}`)
	first, second := e.mcp.Open("browser", ""), e.mcp.Open("browser", "")

	views, kind := e.get("/local/views", http.StatusOK), e.get("/local/views/browser", http.StatusOK)

	for _, page := range []string{views, kind} {
		contains(t, page, `href="/local/views/browser/`+first+`"`, `href="/local/views/browser/`+second+`"`)
	}
	if strings.Contains(kind, "<iframe") {
		t.Error("the page of a kind with a display for each session embeds one display")
	}
}

func TestSessionPageLinksToItsOwnDisplay(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{"browser":{"capabilities":["view"],`+server()+`,
		"view":{"type":"vnc","url":"https://edge.example/novnc/vnc.html?path={session}"}}}`)
	sid := e.mcp.Open("browser", "")

	page := e.get("/local/sessions/"+sid, http.StatusOK)

	contains(t, page, `href="/local/views/browser/`+sid+`"`)
}

func TestFramesMayComeFromTheOriginOfAViewURLWithTemplates(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{"browser":{"capabilities":["view"],`+server()+`,
		"view":{"type":"vnc","url":"https://edge.example:8443/novnc/{session}/vnc.html"}}}`)

	resp := e.do(http.MethodGet, "/local/views", nil, nil)

	if csp := resp.Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "; frame-src https://edge.example:8443") {
		t.Errorf("CSP = %q", csp)
	}
}

func TestSessionDisplayOfAnUnknownSessionIsNotFound(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`,"notes":{`+server()+`},
		"browser":{"capabilities":["view"],`+server()+`,"view":{"type":"vnc","url":"https://edge.example/vnc.html"}}}`)
	other := e.mcp.Open("notes", "")
	shared := e.mcp.Open("browser", "")
	for name, path := range map[string]string{
		"no such session":             "/local/views/screen/abcdefghijklmnopqrstuvwxyz",
		"a session of another kind":   "/local/views/screen/" + other,
		"no such kind":                "/local/views/film/" + other,
		"a kind with one display":     "/local/views/browser/" + shared,
		"the display of an unknown":   "/local/views/screen/abcdefghijklmnopqrstuvwxyz/display/vnc.html",
		"the display of another kind": "/local/views/screen/" + other + "/display/vnc.html",
		"a display without a sidecar": "/local/views/browser/" + shared + "/display/vnc.html",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			resp := e.do(http.MethodGet, path, nil, nil)

			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
			}
		})
	}
}

func TestSessionDisplayOfAnEndedSessionIsNotFound(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)
	e.mcp.End("screen", sid)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid, nil, nil)

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET = %d, want 404", resp.StatusCode)
	}
}

func TestSidecarViewEmbedsTheSessionsDisplayOfThePortal(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid, nil, nil)

	root := "/local/views/screen/" + sid + "/display"
	contains(t, resp.Body, `<iframe class="display" src="`+root+`/vnc.html?autoconnect=1&amp;resize=remote&amp;path=`+strings.TrimPrefix(root, "/")+`/websockify"`)
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "; frame-src 'self'") {
		t.Errorf("CSP = %q", csp)
	}
}

func TestSidecarDisplayPassesTheRequestOnWithoutTheOwnersHeaders(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/app/ui%20x.js?v=1", nil, map[string]string{"Cookie": "sso=secret"})

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d\n%s", resp.StatusCode, resp.Body)
	}
	if want := "display /app/ui%20x.js?v=1\ncookie=\nuser=\n"; resp.Body != want {
		t.Errorf("the sidecar got %q, want %q", resp.Body, want)
	}
}

func TestSidecarDisplayKeepsThePortalsProtection(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/vnc.html", nil, nil)

	if c := resp.Header.Values("Set-Cookie"); len(c) != 0 {
		t.Errorf("the sidecar set a cookie on the portal: %q", c)
	}
	if csp := resp.Header.Values("Content-Security-Policy"); len(csp) != 1 || !strings.Contains(csp[0], "frame-ancestors 'self'") {
		t.Errorf("CSP = %q, want the portal's one, which lets only the portal frame the display", csp)
	}
	if xfo := resp.Header.Values("X-Frame-Options"); len(xfo) != 1 || xfo[0] != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q", xfo)
	}
}

// upgrade asks for a WebSocket to path, with the Origin header when origin is not empty. It gives the status and,
// after 101, the connection.
func upgrade(e *env, path, origin string) (int, io.ReadWriteCloser) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, e.web.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set(HeaderUser, e.user)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := e.web.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		e.t.Fatal("the body of the upgrade is not a connection")
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return resp.StatusCode, conn
}

func TestSidecarDisplayCarriesTheWebSocketOfThePortalsPage(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)

	status, conn := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", e.web.URL)

	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade = %d", status)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ping" {
		t.Errorf("echo = %q, %v", got, err)
	}
}

func TestSidecarDisplayRefusesAWebSocketFromAnotherSite(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)
	for name, origin := range map[string]string{"another site": "https://evil.example", "no origin": "", "a bad origin": "%zz"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			status, _ := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", origin)

			if status != http.StatusForbidden {
				t.Errorf("upgrade = %d, want 403", status)
			}
		})
	}
}

func TestSidecarDisplayTakesOnlyReads(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)
	values := url.Values{"csrf": {e.portal.token(e.user)}}

	resp := e.do(http.MethodPost, "/local/views/screen/"+sid+"/display/vnc.html", strings.NewReader(values.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": e.web.URL})

	if resp.StatusCode < 400 || strings.HasPrefix(resp.Body, "display ") {
		t.Errorf("POST = %d, %q: the sidecar got a change", resp.StatusCode, resp.Body)
	}
}

func TestSidecarDisplayNeedsTheDisplaysFolder(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := boundScreen(e)
	for name, path := range map[string]string{"no slash after display": "/display", "another folder": "/displays/vnc.html", "nothing": "/"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			resp := e.do(http.MethodGet, "/local/views/screen/"+sid+path, nil, nil)

			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
			}
		})
	}
}

func TestSidecarDisplayThatDoesNotRunGivesBadGateway(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind()+`}`)
	sid := e.mcp.Open("screen", "") // No call: the server and its sidecar do not run.

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/vnc.html", nil, nil)

	if resp.StatusCode != http.StatusBadGateway || strings.Contains(resp.Body, e.state) {
		t.Errorf("GET = %d, want 502 without the socket's path\n%s", resp.StatusCode, resp.Body)
	}
}
