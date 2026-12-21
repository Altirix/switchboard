package portal

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

func TestTheDownloadsOfAPeersPagesGiveThePeersFiles(t *testing.T) {
	t.Parallel()
	token := hubToken(t, strings.Repeat("t", 32))
	hub, rea := hubAndPeer(t, token, token)
	for e, content := range map[*env]string{hub: "of the hub", rea: "of the peer"} {
		e.addProject("app", "eda")
		if _, _, err := e.portal.store.Put("app", "fw.bin", "owner", strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	x, err := rea.portal.store.Get("app", "fw.bin")
	if err != nil {
		t.Fatal(err)
	}
	rea.seedRepo("app", map[string]string{"notes/" + x.SHA256[:8] + "/clock.md": "the peer's note"}, nil)

	sample := "/rea/samples/" + x.SHA256 + "?project=app&name=fw.bin"
	evidence := "/rea/evidence?project=app&name=fw.bin&sample=" + x.SHA256

	if got := hub.get(hrefOf(t, hub.get(sample, http.StatusOK), "Download"), http.StatusOK); got != "of the peer" {
		t.Errorf("the download on the peer's sample page = %q", got)
	}
	page := hub.get(evidence, http.StatusOK)
	if got := hub.get(hrefOf(t, page, "Download"), http.StatusOK); got != "the peer's note" {
		t.Errorf("the download on the peer's evidence page = %q", got)
	}
	contains(t, hub.get(hrefOf(t, page, "Download JSON"), http.StatusOK), "/clock.md")
}

// hrefOf gives the address of the link with a text.
func hrefOf(t *testing.T, page, text string) string {
	t.Helper()
	m := regexp.MustCompile(`<a [^>]*href="([^"]*)"[^>]*>` + text + `</a>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("the page has no link %q", text)
	}
	return strings.ReplaceAll(m[1], "&amp;", "&")
}

func TestAPeersResourcesPageKeepsTheColourOfEachProject(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, hostileAnswer(pageType, `{"status":200,"name":"resources","title":"Resources","data":{
		"V":{"projects":[{"name":"app","kind":"code"},{"name":"idle","kind":"code"}]},
		"Chart":{"Lines":[{"Name":"app","Class":"s1"}]}}}`))

	page := hub.get("/rea/resources", http.StatusOK)

	table, _, found := strings.Cut(page, "/rea/projects/idle")
	if !found || strings.Count(table, `class="swatch s1"`) != 1 || strings.Count(table, `class="swatch`) != 1 {
		t.Error("the table does not show the colour of app, or shows one for idle")
	}
}

func TestAPeersPageLinksToTheHubsEndpointsPage(t *testing.T) {
	t.Parallel()
	metrics, _ := fakeMetrics(t, map[string]string{metricUp: ""})
	peer := httptest.NewServer(hostileAnswer(pageType, `{"status":200,"name":"notfound","title":"x","endpoints":false,"data":"x"}`))
	t.Cleanup(peer.Close)
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Endpoints = &gateway.PortalEndpoints{MetricsURL: metrics.URL}
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: peer.URL, TokenFile: hubToken(t, "a-hub-token-of-enough-characters")}}
	})

	contains(t, hub.get("/rea/kinds", http.StatusOK), `<a href="/endpoints">Endpoints</a>`)
}
