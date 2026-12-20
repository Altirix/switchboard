package portal

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// These tests are of a hostile peer: one that runs hostile samples or web pages and serves its own answers through
// the hub (docs/design.md, section 12.7). Its script must not run on the portal's origin.

// hostilePage is a peer's page with each kind of script that it could try.
const hostilePage = `<!doctype html><title>x</title><script>fetch("/api/v1/scopes")</script>` +
	`<script src="/rea/x.js"></script><img src=x onerror="alert(1)"><a href="javascript:alert(1)">x</a>`

// hostileAnswer gives a peer handler that answers with ctype, the header pairs and body.
func hostileAnswer(ctype, body string, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		if ctype != "" {
			w.Header().Set("Content-Type", ctype)
		}
		_, _ = w.Write([]byte(body))
	}
}

// hostileData is a peer's page as data whose text is hostilePage.
var hostileData = `{"status":200,"name":"notfound","title":"x","host":"rea","data":` + strconvQuote(hostilePage) + `}`

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestAPeerPageGetsTheHubsPolicyNotItsOwn(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, hostileAnswer(pageType, hostileData,
		"Content-Security-Policy", "script-src * 'unsafe-inline' 'unsafe-eval'",
		"Set-Cookie", "sso=the-peers-choice; Path=/",
		"Access-Control-Allow-Origin", "https://evil.example",
		"Access-Control-Allow-Credentials", "true",
		"Clear-Site-Data", `"cookies"`,
		"Service-Worker-Allowed", "/",
		"Refresh", "0; url=https://evil.example/",
		"Link", `</rea/x.js>; rel=preload; as=script`,
		"X-Frame-Options", "ALLOWALL",
	))

	resp := hub.do(http.MethodGet, "/rea/sessions", nil, nil)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET a peer's page = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(resp.Body, "<script>fetch") || strings.Contains(resp.Body, `onerror="`) || !strings.Contains(resp.Body, "&lt;script&gt;fetch") {
		t.Errorf("the hub's page holds the peer's markup: %s", resp.Body)
	}
	if got := resp.Header.Values("Content-Security-Policy"); len(got) != 1 || got[0] != pageCSP(hub.portal.peerFrames(hub.portal.peers()["rea"])) {
		t.Errorf("the peer's page has the policy %q, want only the hub's", got)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"script-src 'self';", "object-src 'none'", "worker-src 'none'", "base-uri 'none'", "frame-ancestors 'none'", "form-action 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("the policy %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe") {
		t.Errorf("the policy %q allows inline script or eval", csp)
	}
	for _, h := range []string{"Set-Cookie", "Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Clear-Site-Data", "Service-Worker-Allowed", "Refresh", "Link"} {
		if v := resp.Header.Values(h); len(v) != 0 {
			t.Errorf("the hub passed on the peer's %s: %q", h, v)
		}
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("the peer's page may be framed or sniffed: %v", resp.Header)
	}
}

func TestTheHubRefusesAPeerAnswerThatABrowserCouldRun(t *testing.T) {
	t.Parallel()
	for _, ctype := range []string{
		"text/javascript", "application/javascript; charset=utf-8", "text/css", "application/xhtml+xml", "text/xml",
		"application/xml", "application/wasm", "text/html;;", "TEXT/JAVASCRIPT", "text/html", "text/html; charset=utf-8",
	} {
		t.Run(ctype, func(t *testing.T) {
			t.Parallel()
			hub := fakePeerHub(t, hostileAnswer(ctype, `alert(document.cookie)`))

			resp := hub.do(http.MethodGet, "/rea/x.js", nil, nil)

			if resp.StatusCode != http.StatusBadGateway || strings.Contains(resp.Body, "alert(") {
				t.Errorf("GET a peer's %q = %d, want 502 without the peer's body", ctype, resp.StatusCode)
			}
			if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") || resp.Header.Get("Content-Security-Policy") != hub.portal.csp {
				t.Errorf("the refusal is not the hub's own page: %v", resp.Header)
			}
		})
	}
}

func TestAPeersRefusedAnswerLeavesThePeerUp(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, hostileAnswer("text/javascript", `alert(1)`))

	hub.do(http.MethodGet, "/rea/x.js", nil, nil)

	if down := hub.portal.peers()["rea"].err; down != "" {
		t.Errorf("a refused answer marked the peer down: %q", down)
	}
}

func TestAPeerAnswerThatIsNotAPageCannotRunAsOne(t *testing.T) {
	t.Parallel()
	svg := `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(document.cookie)</script></svg>`
	for name, c := range map[string]struct{ ctype, body string }{
		"an SVG with script": {"image/svg+xml", svg},
		"an image":           {"image/png", "\x89PNG"},
		"JSON":               {"application/json", `{"a":"<script>alert(1)</script>"}`},
		"the event stream":   {"text/event-stream", "data: x\n\n"},
		"an error":           {"text/plain; charset=utf-8", "<script>alert(1)</script>"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := fakePeerHub(t, hostileAnswer(c.ctype, c.body, "Content-Security-Policy", "default-src *"))

			resp := hub.do(http.MethodGet, "/rea/views/cad/images/p/c/a.svg", nil, nil)

			if resp.StatusCode != http.StatusOK || resp.Body != c.body {
				t.Fatalf("GET %s = %d, want the peer's answer", name, resp.StatusCode)
			}
			if got := resp.Header.Values("Content-Security-Policy"); len(got) != 1 || got[0] != inertCSP {
				t.Errorf("%s has the policy %q, want %q", name, got, inertCSP)
			}
			if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Type") != c.ctype {
				t.Errorf("%s may be sniffed: %v", name, resp.Header)
			}
		})
	}
}

func TestAPeerDownloadIsSavedNotShown(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ ctype, disposition string }{
		"a download shown inline": {"application/octet-stream", "inline"},
		"an answer of no type":    {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var header []string
			if c.disposition != "" {
				header = []string{"Content-Disposition", c.disposition}
			}
			hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
				// No type at all: the peer's server guesses none from the body.
				w.Header()["Content-Type"] = nil
				hostileAnswer(c.ctype, hostilePage, header...)(w, r)
			})

			resp := hub.do(http.MethodGet, "/rea/api/v1/projects/p/samples/s/content", nil, nil)

			if resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("Content-Disposition") != "attachment" {
				t.Errorf("%s = %q, %q, want a download", name, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"))
			}
		})
	}
}

func TestAPeerRedirectStaysOnThePortal(t *testing.T) {
	t.Parallel()
	for loc, want := range map[string]int{
		"/rea/sessions?msg=ended":       http.StatusSeeOther,
		"https://evil.example/":         http.StatusBadGateway,
		"//evil.example/":               http.StatusBadGateway,
		`/\evil.example/`:               http.StatusBadGateway,
		"javascript:alert(1)":           http.StatusBadGateway,
		"http://evil.example/rea/x?y=1": http.StatusBadGateway,
	} {
		t.Run(loc, func(t *testing.T) {
			t.Parallel()
			hub := fakePeerHub(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", loc)
				w.WriteHeader(http.StatusSeeOther)
			})

			resp := hub.do(http.MethodGet, "/rea/sessions/s/end", nil, nil)

			if resp.StatusCode != want {
				t.Errorf("a peer's redirect to %q = %d, want %d", loc, resp.StatusCode, want)
			}
		})
	}
}

func TestTheHubServesNoStaticFileOfAPeer(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	hub := fakePeerHub(t, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = w.Write([]byte("alert(1)"))
	})

	for _, path := range []string{"/rea/static/portal.js", "/rea/static", "/rea//static/portal.js"} {
		if resp := hub.do(http.MethodGet, path, nil, nil); resp.StatusCode == http.StatusOK {
			t.Errorf("GET %s = 200", path)
		}
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the hub asked the peer %d times for a static file", n)
	}
}

func TestTheHubPassesOnNoWebSocketButADisplays(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	hub := fakePeerHub(t, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	upgrade := map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Origin": hub.web.URL}

	other := hub.do(http.MethodGet, "/rea/api/v1/events", nil, upgrade)
	upgrade["Origin"] = "https://evil.example"
	foreign := hub.do(http.MethodGet, "/rea/views/screen/s1/display/websockify", nil, upgrade)
	delete(upgrade, "Origin")
	none := hub.do(http.MethodGet, "/rea/views/screen/s1/display/websockify", nil, upgrade)

	if other.StatusCode != http.StatusBadRequest || foreign.StatusCode != http.StatusForbidden || none.StatusCode != http.StatusForbidden {
		t.Errorf("WebSockets = %d (not a display), %d (another site), %d (no Origin); want 400, 403, 403",
			other.StatusCode, foreign.StatusCode, none.StatusCode)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the hub passed on %d refused WebSockets", n)
	}
}

func TestAPeerPageMayFrameOnlyPlainOriginsOfItsViews(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, peerWithKinds(t,
		gateway.KindInfo{Name: "web", Kind: gateway.Kind{View: &gateway.ViewConfig{Type: gateway.ViewVNC, URL: "https://view.example:8443/vnc.html?path={session}"}}},
		gateway.KindInfo{Name: "bad", Kind: gateway.Kind{View: &gateway.ViewConfig{Type: gateway.ViewVNC, URL: "https://e.example;script-src*/x"}}},
		gateway.KindInfo{Name: "screen", Kind: gateway.Kind{View: &gateway.ViewConfig{Type: gateway.ViewVNC, Sidecar: "display", Web: "/x"}}},
	))
	hub.portal.PollPeers(t.Context())

	csp := hub.do(http.MethodGet, "/rea/views/web", nil, nil).Header.Get("Content-Security-Policy")

	if !strings.HasSuffix(csp, "; frame-src 'self' https://edge.example https://view.example:8443") {
		t.Errorf("the peer's page has the policy %q, want frames of the hub's view, the peer's view and the display", csp)
	}
}

// peerWithKinds is a peer that gives kinds on its host API, and a page on each other path.
func peerWithKinds(t *testing.T, kinds ...gateway.KindInfo) http.HandlerFunc {
	t.Helper()
	info, err := json.Marshal(HostInfo{VersionInfo: VersionInfo{Host: "rea"}, KindDetails: kinds})
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/host" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(info)
			return
		}
		hostileAnswer(pageType, hostileData)(w, r)
	}
}

func TestTheHubRefusesAPeerPageThatItCannotRender(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"not JSON":                  "<html>",
		"an unknown page":           `{"status":200,"name":"evil","data":"x"}`,
		"a bad status":              `{"status":99,"name":"notfound","data":"x"}`,
		"data of no fit":            `{"status":200,"name":"notfound","data":{"a":1}}`,
		"too large":                 `{"status":200,"name":"notfound","data":"` + strings.Repeat("x", maxPage) + `"}`,
		"a field of the wrong type": `{"status":200,"name":"projects","data":{"Projects":[{"Live":"many"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := fakePeerHub(t, hostileAnswer(pageType, body))

			resp := hub.do(http.MethodGet, "/rea/sessions", nil, nil)

			if resp.StatusCode != http.StatusBadGateway || !strings.Contains(resp.Body, "does not pass on") {
				t.Errorf("GET = %d %s, want 502", resp.StatusCode, resp.Body)
			}
		})
	}
}

// displayHub gives a hub whose kind screen has a display with the files of web, and whose peer rea is h.
func displayHub(t *testing.T, web string, h http.Handler) *env {
	t.Helper()
	peer := httptest.NewServer(h)
	t.Cleanup(peer.Close)
	token := hubToken(t, "a-hub-token-of-enough-characters")
	state, err := os.MkdirTemp("", "sbh") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",
		"portal":{"listen":"z","trustedProxies":["127.0.0.1","::1/128"],"peers":{"rea":{"url":"` + peer.URL + `","tokenFile":"` + token + `"}}},
		"kinds":{` + screenKind(web) + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(t.Context(), srv, cfg, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	t.Cleanup(func() {
		front.Close()
		srv.Shutdown()
	})
	p.PollPeers(t.Context())
	return &env{t: t, cfg: cfg, srv: srv, portal: p, web: front, state: state, user: "owner"}
}

func TestTheHubServesAPeerDisplaysFilesFromItsOwnFolder(t *testing.T) {
	t.Parallel()
	web := t.TempDir()
	page := `<!doctype html><script>start()</script>`
	if err := os.WriteFile(filepath.Join(web, "vnc.html"), []byte(page), 0o600); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	kinds := peerWithKinds(t, gateway.KindInfo{Name: "screen", Kind: gateway.Kind{View: &gateway.ViewConfig{Type: gateway.ViewVNC, Sidecar: "display", Web: "/x"}}})
	hub := displayHub(t, web, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/host" {
			asked.Add(1)
		}
		kinds(w, r)
	}))

	resp := hub.do(http.MethodGet, "/rea/views/screen/s1/display/vnc.html", nil, nil)
	missing := hub.do(http.MethodGet, "/rea/views/screen/s1/display/app/ui.js", nil, nil)
	unknown := hub.do(http.MethodGet, "/rea/views/other/s1/display/vnc.html", nil, nil)

	if resp.StatusCode != http.StatusOK || resp.Body != page {
		t.Fatalf("GET a peer's display page = %d %q, want the hub's own file", resp.StatusCode, resp.Body)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); csp != displayCSP(scriptHashes([]byte(page))) {
		t.Errorf("the display page has the policy %q", csp)
	}
	if resp.Header.Get("X-Frame-Options") != "SAMEORIGIN" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("the display page has the headers %v", resp.Header)
	}
	if missing.StatusCode != http.StatusNotFound || unknown.StatusCode != http.StatusNotFound {
		t.Errorf("a file the hub lacks = %d, a kind without a display = %d; want 404 for both", missing.StatusCode, unknown.StatusCode)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the hub asked the peer %d times for a display's file", n)
	}
}

func TestAHubWithoutDisplayFilesShowsNoPeerDisplay(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, peerWithKinds(t, gateway.KindInfo{Name: "screen", Kind: gateway.Kind{View: &gateway.ViewConfig{Type: gateway.ViewVNC, Sidecar: "display", Web: "/x"}}}))
	hub.portal.PollPeers(t.Context())

	resp := hub.do(http.MethodGet, "/rea/views/screen/s1/display/vnc.html", nil, nil)

	if resp.StatusCode != http.StatusNotFound || strings.Contains(resp.Body, "<script>fetch") {
		t.Fatalf("GET a peer's display on a hub without noVNC = %d, want 404 without the peer's page", resp.StatusCode)
	}
	contains(t, resp.Body, "portal.viewWeb")
}

// A hub with no display kind of its own shows a peer's display from portal.viewWeb.
func TestAHubShowsAPeerDisplayFromItsViewWeb(t *testing.T) {
	t.Parallel()
	web := t.TempDir()
	if err := os.WriteFile(filepath.Join(web, "vnc.html"), []byte("<!doctype html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	peer := httptest.NewServer(peerWithKinds(t, gateway.KindInfo{Name: "screen", Kind: gateway.Kind{View: &gateway.ViewConfig{Type: gateway.ViewVNC, Sidecar: "display", Web: "/x"}}}))
	t.Cleanup(peer.Close)
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: peer.URL, TokenFile: token}}
		c.ViewWeb = web
	})
	hub.portal.PollPeers(t.Context())

	resp := hub.do(http.MethodGet, "/rea/views/screen/s1/display/vnc.html", nil, nil)

	if resp.StatusCode != http.StatusOK || resp.Body != "<!doctype html>" {
		t.Fatalf("GET a peer's display = %d %q, want the file of portal.viewWeb", resp.StatusCode, resp.Body)
	}
}

func TestTheHubCarriesTheWebSocketOfAPeersDisplay(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Set-Cookie: sso=the-peers-choice\r\nContent-Security-Policy: script-src *\r\n\r\n" + r.URL.Path + "\n")
		_ = rw.Flush()
		got := make([]byte, 4)
		if _, err := io.ReadFull(rw, got); err == nil {
			_, _ = rw.Write(got)
			_ = rw.Flush()
		}
	})

	status, header, _, conn := upgrade(hub, "/rea/views/screen/s1/display/websockify", hub.web.URL)

	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade through the hub = %d", status)
	}
	for _, h := range []string{"Set-Cookie", "Content-Security-Policy"} {
		if v := header.Values(h); len(v) != 0 {
			t.Errorf("the hub passed on the peer's %s on the WebSocket: %q", h, v)
		}
	}
	r := bufio.NewReader(conn)
	if line, err := r.ReadString('\n'); err != nil || line != "/rea/views/screen/s1/display/websockify\n" {
		t.Errorf("the peer got %q, %v", line, err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(r, got); err != nil || string(got) != "ping" {
		t.Errorf("echo = %q, %v", got, err)
	}
}
