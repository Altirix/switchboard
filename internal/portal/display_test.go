package portal

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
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
	p, err := New(t.Context(), srv, cfg, nil, Options{})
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
	return &env{t: t, cfg: cfg, srv: srv, portal: p, web: web, mcp: &mcptest.Client{T: t, Base: mcpSrv.URL, HTTP: gatewaytest.Client(mcpSrv.Client())}, state: state, user: "owner"}
}

// server is a kind's server: the fake MCP server of this test binary.
func server() string {
	return `"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}}`
}

// screenKind is a kind whose sessions each have a display from the sidecar "display", with the files of web.
func screenKind(web string) string {
	return `"screen":{"capabilities":["sidecars","view"],` + server() + `,
		"sidecars":{"display":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"` + testmcp.ModeDisplay + `","` +
		testmcp.SocketVar + `":"{sidecar.display.socket}"}}},
		"view":{"type":"vnc","sidecar":"display","web":"` + web + `"}}`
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

	contains(t, page, `<iframe id="display" class="display" src="https://edge.example/novnc/vnc.html?path=vnc/browser/`+sid+`"`, `href="/local/sessions/`+sid+`"`)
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
	e := newViewEnv(t, `{`+screenKind(t.TempDir())+`,"notes":{`+server()+`},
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
	e := newViewEnv(t, `{`+screenKind(t.TempDir())+`}`)
	sid := boundScreen(e)
	e.mcp.End("screen", sid)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid, nil, nil)

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET = %d, want 404", resp.StatusCode)
	}
}

func TestSidecarViewEmbedsTheSessionsDisplayOfThePortal(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(t.TempDir())+`}`)
	sid := boundScreen(e)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid, nil, nil)

	root := "/local/views/screen/" + sid + "/display"
	contains(t, resp.Body, `<iframe id="display" class="display" sandbox="allow-scripts allow-forms" data-display src="`+root+`/vnc.html?autoconnect=1&amp;resize=remote&amp;path=`+strings.TrimPrefix(root, "/")+`/websockify"`)
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "; frame-src 'self'") {
		t.Errorf("CSP = %q", csp)
	}
}

// noVNCFiles are files like noVNC's: a page with a stylesheet, an image, a sound, a script and modules that import each
// other from other folders.
func noVNCFiles() map[string]string {
	return map[string]string{
		"vnc.html": `<html><head><link rel="icon" href="app/icon.ico"><link rel="stylesheet" href="app/styles/base.css">
			<script src="app/plain.js"></script><script type="module" src="app/error.js"></script>
			<script type="module">import UI from "./app/ui.js";</script></head>
			<body><img src="app/logo.svg"><img src="https://other.example/x.png"></body></html>`,
		"app/styles/base.css": `a { background: url("../logo.svg") } b { background: url(data:image/png;base64,AA) }`,
		"app/plain.js":        "plain()",
		"app/error.js":        "failed();\n",
		"app/ui.js":           "import { log } from '../core/log.js';\nexport default {};\n",
		"core/log.js":         "import UI from \"../app/ui.js\";\nexport { log } from './deep.js';\n",
		"core/deep.js":        "export const log = 1;\n",
		"app/logo.svg":        "<svg/>",
		"websockify":          "a file of the same name as the WebSocket\n",
	}
}

// writeWeb writes files to a new folder.
func writeWeb(t *testing.T, files map[string]string) string {
	t.Helper()
	web := t.TempDir()
	for name, body := range files {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(web, name)), 0o700))
		must(t, os.WriteFile(filepath.Join(web, name), []byte(body), 0o600))
	}
	return web
}

func noVNC(t *testing.T) string {
	t.Helper()
	return writeWeb(t, noVNCFiles())
}

func inBase64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestSidecarDisplayIsOneDocumentWithAllItsFiles(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/vnc.html", nil, nil)

	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET = %d, Content-Type %q\n%s", resp.StatusCode, ct, resp.Body)
	}
	svg := "data:image/svg+xml;base64," + inBase64("<svg/>")
	contains(t, resp.Body, `<img src="`+svg+`">`, `background: url("`+svg+`")`, `url("data:image/png;base64,AA")`,
		"<script>plain()</script>", `import "display:/app/error.js";`, `import UI from "display:/app/ui.js";`,
		`"display:/app/ui.js":"data:text/javascript;base64,`+inBase64("import { log } from \"display:/core/log.js\";\nexport default {};\n")+`"`,
		`"display:/core/log.js":"data:text/javascript;base64,`+inBase64("import UI from \"display:/app/ui.js\";\nexport { log } from \"display:/core/deep.js\";\n")+`"`,
		`"display:/core/deep.js":`, "https://other.example/x.png")
	if strings.Contains(resp.Body, "icon.ico") {
		t.Error("the page still names a file that it does not hold")
	}
	if socket, first := strings.Index(resp.Body, "window.WebSocket ="), strings.Index(resp.Body, "plain()"); socket < 0 || socket > first {
		t.Error("the page's scripts run before its WebSocket is replaced")
	}
}

func TestSidecarDisplayRunsApartFromThePortal(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)

	around := e.get("/local/views/screen/"+sid, http.StatusOK)
	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/vnc.html", nil, nil)

	contains(t, around, `sandbox="allow-scripts allow-forms" data-display`, `href="#display"`)
	csp := resp.Header.Values("Content-Security-Policy")
	if len(csp) != 1 {
		t.Fatalf("CSP = %q, want one", csp)
	}
	rules := map[string][]string{}
	for rule := range strings.SplitSeq(csp[0], ";") {
		f := strings.Fields(rule)
		rules[f[0]] = f[1:]
	}
	// Without allow-same-origin, the page has an origin of its own, also in a tab of its own.
	if got := strings.Join(rules["sandbox"], " "); got != "allow-scripts allow-forms" {
		t.Errorf("sandbox = %q", got)
	}
	if got := strings.Join(rules["default-src"], " "); got != "'none'" || rules["connect-src"] != nil {
		t.Errorf("default-src = %q, connect-src = %q: want no connection", got, rules["connect-src"])
	}
	if got := strings.Join(rules["frame-ancestors"], " "); got != "'self'" {
		t.Errorf("frame-ancestors = %q", got)
	}
	// Each inline script of the page is allowed by its hash, and no other.
	scripts := scriptTag.FindAllStringSubmatch(resp.Body, -1)
	for _, m := range scripts {
		sum := sha256.Sum256([]byte(m[2]))
		if h := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; !slices.Contains(rules["script-src"], h) {
			t.Errorf("script-src does not allow the page's script %.40q", m[2])
		}
	}
	if want := len(scripts) + 1; len(rules["script-src"]) != want || !slices.Contains(rules["script-src"], "data:") {
		t.Errorf("script-src = %q, want the %d scripts and data:", rules["script-src"], len(scripts))
	}
	if xfo := resp.Header.Values("X-Frame-Options"); len(xfo) != 1 || xfo[0] != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q", xfo)
	}
}

func TestSidecarDisplayWithAProblemInItsFilesGivesNoPage(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"a module that is missing":     {"vnc.html": `<script type="module" src="gone.js"></script>`},
		"a stylesheet out of view.web": {"vnc.html": `<link rel="stylesheet" href="../../../../../../etc/passwd">`},
		"a file over the limit":        {"vnc.html": `<img src="huge.png">`, "huge.png": strings.Repeat("a", maxDisplayFile+1)},
		"many files over the limit":    {"vnc.html": strings.Repeat(`<img src="big.png">`, 9), "big.png": strings.Repeat("a", maxDisplayFile)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newViewEnv(t, `{`+screenKind(writeWeb(t, files))+`}`)
			sid := boundScreen(e)

			resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/vnc.html", nil, nil)

			if resp.StatusCode != http.StatusInternalServerError || strings.Contains(resp.Body, "<script") || strings.Contains(resp.Body, "root:") {
				t.Errorf("GET = %d %.200q, want 500 without the page", resp.StatusCode, resp.Body)
			}
		})
	}
}

func TestSidecarDisplayNeverShowsAPageOfTheSidecar(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)
	for name, path := range map[string]string{
		"a file not in view.web":        "/display/evil.html",
		"a script of view.web":          "/display/app/ui.js",
		"a folder of view.web":          "/display/app/",
		"the root of the display":       "/display/",
		"a path out of view.web":        "/display/app/..%2F..%2F..%2Fetc%2Fpasswd",
		"the WebSocket without upgrade": "/display/websockify",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			resp := e.do(http.MethodGet, "/local/views/screen/"+sid+path, nil, nil)

			if resp.StatusCode != http.StatusNotFound || strings.Contains(resp.Body, "sidecar page") {
				t.Errorf("GET %s = %d, want 404 without the sidecar's page\n%s", path, resp.StatusCode, resp.Body)
			}
		})
	}
}

// upgrade asks for a WebSocket to path, with the Origin header when origin is not empty. It gives the status, the
// header, the body of a refusal and, after 101, the connection.
func upgrade(e *env, path, origin string) (int, http.Header, string, io.ReadWriteCloser) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, e.web.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set(HeaderUser, e.user)
	req.Header.Set("Cookie", "sso=secret")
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
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header, string(b), nil
	}
	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		e.t.Fatal("the body of the upgrade is not a connection")
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return resp.StatusCode, resp.Header, "", conn
}

func TestSidecarDisplayCarriesTheWebSocketOfThePortalsPage(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)

	status, _, _, conn := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", e.web.URL)

	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade = %d", status)
	}
	r := bufio.NewReader(conn)
	if line, err := r.ReadString('\n'); err != nil || line != "cookie= user=\n" {
		t.Errorf("the sidecar got %q, %v: want no cookie and no user", line, err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(r, got); err != nil || string(got) != "ping" {
		t.Errorf("echo = %q, %v", got, err)
	}
}

func TestSidecarDisplaySetsNoCookieOfTheSidecar(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)

	_, header, _, _ := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", e.web.URL)

	if c := header.Values("Set-Cookie"); len(c) != 0 {
		t.Errorf("the sidecar set a cookie on the portal: %q", c)
	}
}

func TestSidecarDisplayGivesNoRefusalOfTheSidecar(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)

	status, _, body, _ := upgrade(e, "/local/views/screen/"+sid+"/display/websockify?refuse", e.web.URL)

	if status != http.StatusBadGateway || strings.Contains(body, "sidecar refusal") {
		t.Errorf("upgrade = %d, %q: want 502 with the portal's own text", status, body)
	}
}

func TestSidecarDisplayTakesAWebSocketOnlyAtItsPath(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)

	status, _, _, _ := upgrade(e, "/local/views/screen/"+sid+"/display/other", e.web.URL)

	if status != http.StatusNotFound {
		t.Errorf("upgrade = %d, want 404", status)
	}
}

func TestSidecarDisplayRefusesAWebSocketFromAnotherSite(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)
	for name, origin := range map[string]string{"another site": "https://evil.example", "no origin": "", "a bad origin": "%zz"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			status, _, _, _ := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", origin)

			if status != http.StatusForbidden {
				t.Errorf("upgrade = %d, want 403", status)
			}
		})
	}
}

func TestSidecarDisplayTakesOnlyReads(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)
	values := url.Values{"csrf": {e.portal.token(e.user)}}

	resp := e.do(http.MethodPost, "/local/views/screen/"+sid+"/display/vnc.html", strings.NewReader(values.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": e.web.URL})

	if resp.StatusCode < 400 {
		t.Errorf("POST = %d, want a refusal", resp.StatusCode)
	}
}

func TestSidecarDisplayNeedsTheDisplaysFolder(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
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
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := e.mcp.Open("screen", "") // No call: the server and its sidecar do not run.

	status, _, body, _ := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", e.web.URL)

	if status != http.StatusBadGateway || strings.Contains(body, e.state) {
		t.Errorf("upgrade = %d, want 502 without the socket's path\n%s", status, body)
	}
}

func TestSidecarDisplayTakesAWebSocketOnlyWithTheUpgradeOfTheConnection(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(noVNC(t))+`}`)
	sid := boundScreen(e)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/websockify", nil,
		map[string]string{"Upgrade": "websocket", "Connection": "keep-alive", "Origin": e.web.URL})

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET = %d, want 404", resp.StatusCode)
	}
}

func TestSidecarDisplayRefusesAPageOverItsLimit(t *testing.T) {
	t.Parallel()
	web := t.TempDir()
	if err := os.WriteFile(filepath.Join(web, "huge.html"), bytes.Repeat([]byte("a"), maxDisplayFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newViewEnv(t, `{`+screenKind(web)+`}`)
	sid := boundScreen(e)

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/huge.html", nil, nil)

	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(resp.Body, "aaaa") {
		t.Errorf("GET = %d, want 500 without the page", resp.StatusCode)
	}
}

func TestSidecarDisplayWhoseFolderWentIsNotFound(t *testing.T) {
	t.Parallel()
	web := noVNC(t)
	e := newViewEnv(t, `{`+screenKind(web)+`}`)
	sid := boundScreen(e)
	if err := os.RemoveAll(web); err != nil {
		t.Fatal(err)
	}

	resp := e.do(http.MethodGet, "/local/views/screen/"+sid+"/display/vnc.html", nil, nil)

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET = %d, want 404", resp.StatusCode)
	}
}
