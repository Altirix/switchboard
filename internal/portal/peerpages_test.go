package portal

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// peerOwnPage gives the page that the peer makes itself for a request with the hub's token: the same data that it
// sends the hub, rendered with the peer's templates.
func peerOwnPage(t *testing.T, rea *env, token, path string) string {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(HeaderUser, "owner")
	req.Header.Set(HeaderHub, "local")
	req.Header.Set(HeaderHosts, "local,rea")
	w := httptest.NewRecorder()
	rea.portal.ServeHTTP(w, req)
	return w.Body.String()
}

var (
	mainPart  = regexp.MustCompile(`(?s)<main.*</main>`)
	formToken = regexp.MustCompile(`[0-9a-f]{64}`)
)

// mainOf gives the main part of a page, without its form tokens.
func mainOf(page string) string {
	return formToken.ReplaceAllString(mainPart.FindString(page), "TOKEN")
}

func TestTheHubRendersEachPeerPageAsThePeerWould(t *testing.T) {
	t.Parallel()
	token := strings.Repeat("t", 32)
	hub, rea := hubAndPeer(t, hubToken(t, token), hubToken(t, token))
	for name, kind := range map[string]string{"app": "code", "board": "eda", "bus": "iface", "log": "rec", "pcb": "cad", "bin": "re", "repo": "flaky"} {
		if _, err := rea.srv.AddProject(t.Context(), gateway.Project{Name: name, Kind: kind, Repo: "git@github.com:o/" + name + ".git"}); err != nil {
			t.Fatal(err)
		}
	}
	hub.portal.PollPeers(t.Context())

	for _, path := range []string{
		"/rea/sessions", "/rea/sessions/nope", "/rea/projects", "/rea/projects/new", "/rea/projects/app", "/rea/projects/repo",
		"/rea/projects/app/drain", "/rea/drain", "/rea/kinds", "/rea/kinds?host=rea&kind=eda", "/rea/audit?refused=1",
		"/rea/resources?range=6h", "/rea/views", "/rea/views/pcb", "/rea/views/browser", "/rea/samples?project=app",
		"/rea/samples/" + strings.Repeat("0", 64) + "?project=app", "/rea/branches?project=board", "/rea/units?project=board",
		"/rea/changes?project=bus", "/rea/evidence?project=bin", "/rea/units?project=log",
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			own := peerOwnPage(t, rea, token, path)
			resp := hub.do(http.MethodGet, path, nil, nil)

			if resp.StatusCode >= 500 || mainOf(resp.Body) == "" {
				t.Fatalf("GET %s through the hub = %d %s", path, resp.StatusCode, resp.Body)
			}
			if got, want := mainOf(resp.Body), mainOf(own); got != want {
				t.Errorf("the hub's page differs from the peer's:\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestEachPageAPeerMaySendHasATemplate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for name := range pageTypes {
		if e.portal.pages.byName[name] == nil {
			t.Errorf("page %s has no template", name)
		}
	}
}

func TestOnlyTheHubGetsAPageAsData(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	resp := e.do(http.MethodGet, "/local/projects", nil, map[string]string{HeaderPage: "data"})

	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "text/html") {
		t.Errorf("a page as data for the edge = %d %s", resp.StatusCode, ct)
	}
}

func TestAPeerChangeNeedsTheHubsOwnFormToken(t *testing.T) {
	t.Parallel()
	token := strings.Repeat("t", 32)
	hub, rea := hubAndPeer(t, hubToken(t, token), hubToken(t, token))
	form := func(csrf string) int {
		values := url.Values{"confirm": {"rea"}, "csrf": {csrf}}
		return hub.do(http.MethodPost, "/rea/drain", strings.NewReader(values.Encode()),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL}).StatusCode
	}

	peers, other := form(rea.portal.token(hub.user)), form("")
	api := hub.do(http.MethodPost, "/rea/api/v1/drain", nil, map[string]string{"Origin": hub.web.URL}).StatusCode

	if peers != http.StatusForbidden || other != http.StatusForbidden || api != http.StatusForbidden || rea.srv.Drained("").Draining {
		t.Errorf("changes without the hub's token = %d, %d, API without its header %d", peers, other, api)
	}
}
