package portal

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// fakePeerHub gives a hub whose peer "rea" is the handler h.
func fakePeerHub(t *testing.T, h http.HandlerFunc) *env {
	t.Helper()
	peer := httptest.NewServer(h)
	t.Cleanup(peer.Close)
	token := hubToken(t, "a-hub-token-of-enough-characters")
	return newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: peer.URL, TokenFile: token}}
	})
}

func TestTheHubSendsAPeerNoCookieOfTheEdge(t *testing.T) {
	t.Parallel()
	got := make(chan string, 1)
	hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Cookie")
		w.WriteHeader(http.StatusOK)
	})

	hub.do(http.MethodGet, "/rea/sessions", nil, map[string]string{"Cookie": "sso=the-owners-sign-in"})

	if c := <-got; c != "" {
		t.Errorf("the peer got the cookie %q", c)
	}
}

func TestAPeerSetsNoCookieThroughTheHub(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "sso=the-peers-choice; Path=/")
		w.WriteHeader(http.StatusOK)
	})

	resp := hub.do(http.MethodGet, "/rea/sessions", nil, nil)

	if c := resp.Header.Values("Set-Cookie"); resp.StatusCode != http.StatusOK || len(c) != 0 {
		t.Errorf("the hub answered %d with the cookies %q", resp.StatusCode, c)
	}
}

func TestTheKeyPageOfAPeerProjectHasThePortalsSecurityHeaders(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.peerForm("/rea/projects", url.Values{"name": {"fw"}, "kind": {"code"}})

	if !strings.Contains(page.Body, "Copy the key now.") {
		t.Fatalf("add through the hub's form = %d, want the key page", page.StatusCode)
	}
	if csp := page.Header.Get("Content-Security-Policy"); csp != hub.portal.csp {
		t.Errorf("the key page has the policy %q, want the portal's %q", csp, hub.portal.csp)
	}
	if page.Header.Get("X-Frame-Options") != "DENY" || page.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("the key page may be framed or sniffed: %v", page.Header)
	}
}

func TestAPageFormMustBeURLEncoded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("repo", "https://example.com/other.git"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	resp := e.do(http.MethodPost, "/local/projects/app/edit?csrf="+e.portal.token(e.user), &body,
		map[string]string{"Content-Type": mw.FormDataContentType(), "Origin": e.web.URL})

	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("a multipart edit = %d, want %d", resp.StatusCode, http.StatusUnsupportedMediaType)
	}
	if pr, _ := e.portal.project("app"); pr.Repo != "" {
		t.Errorf("the refused form changed the project: %+v", pr)
	}
}

func TestAPageFormOverItsLimitIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	values := url.Values{"csrf": {e.portal.token(e.user)}, "confirm": {"app"}, "pad": {strings.Repeat("x", maxForm)}}

	resp := e.do(http.MethodPost, "/local/projects/app/remove", strings.NewReader(values.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": e.web.URL})

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a form of %d bytes = %d, want %d", len(values.Encode()), resp.StatusCode, http.StatusRequestEntityTooLarge)
	}
	if _, err := e.portal.project("app"); err != nil {
		t.Errorf("the refused form removed the project: %v", err)
	}
}

func TestAPeerAnswerOverItsLimitMakesNoScope(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"name":"fw","pad":"` + strings.Repeat("x", maxPeerAnswer) + `"}`))
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, hub.web.URL+"/rea/api/v1/projects",
		strings.NewReader(`{"name":"fw","kind":"code"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(HeaderUser, hub.user)
	req.Header.Set(HeaderRequest, "1")

	resp, err := hub.web.Client().Do(req)

	if err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusCreated {
			t.Errorf("the hub passed on an answer over %d bytes", maxPeerAnswer)
		}
	}
	if _, err := hub.portal.scopes.Get("fw"); err == nil {
		t.Error("the hub made a scope from an answer over its limit")
	}
}

func TestTheHubFollowsNoRedirectOfAPeer(t *testing.T) {
	t.Parallel()
	got := make(chan string, 1)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)
	hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/v1/host", http.StatusFound)
	})

	hub.portal.PollPeers(t.Context())

	select {
	case auth := <-got:
		t.Errorf("the hub followed the peer's redirect to another service, with the token %q", auth)
	default:
	}
	contains(t, hub.get("/hosts", http.StatusOK), "HTTP 302")
}

func TestAPageFormThatIsNotURLEncodingIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")

	resp := e.do(http.MethodPost, "/local/projects/app/remove", strings.NewReader("csrf="+e.portal.token(e.user)+"&confirm=%zz"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": e.web.URL})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a form that is not URL encoding = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}
	if _, err := e.portal.project("app"); err != nil {
		t.Errorf("the refused form removed the project: %v", err)
	}
}

func TestThePortalAnswersOnlyToItsOwnNames(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(c *gateway.PortalListener) { c.PublicNames = []string{"portal.example"} })
	for host, want := range map[string]int{
		"portal.example": http.StatusOK, "Portal.Example.:443": http.StatusOK, "edge.example": http.StatusOK,
		"localhost:8413": http.StatusOK, "127.0.0.1:8413": http.StatusOK, "[::1]:8413": http.StatusOK,
		"evil.example": http.StatusMisdirectedRequest, "portal.example.evil.example": http.StatusMisdirectedRequest,
		"x.portal.example": http.StatusMisdirectedRequest, "": http.StatusMisdirectedRequest, ":8413": http.StatusMisdirectedRequest,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/kinds", nil)
		r.RemoteAddr, r.Host = "127.0.0.1:5000", host
		r.Header.Set(HeaderUser, "owner")
		w := httptest.NewRecorder()

		e.portal.ServeHTTP(w, r)

		if w.Code != want {
			t.Errorf("Host %q = %d, want %d", host, w.Code, want)
		}
	}
}

func TestWithoutAnyNameThePortalAnswersToNoHostName(t *testing.T) {
	t.Parallel()
	e := newBareEnv(t, `{"notes":{`+server()+`}}`)
	for path, want := range map[string]int{
		"/": http.StatusMisdirectedRequest,
		// The edge's check needs a key, not a user, and the edge calls it by any name.
		"/_scope/check": http.StatusUnauthorized,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		r.RemoteAddr, r.Host = "127.0.0.1:5000", "gateway.lan:8413"
		r.Header.Set(HeaderUser, "owner")
		w := httptest.NewRecorder()

		e.portal.ServeHTTP(w, r)

		if w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
}
