package portal

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// kindRowOf gives the row of the Kinds page of a kind of a host.
func kindRowOf(t *testing.T, page, host, kind string) string {
	t.Helper()
	at := strings.Index(page, `?host=`+host+`&amp;kind=`+kind+`#`)
	if at < 0 {
		t.Fatalf("the page has no row of kind %s on host %s", kind, host)
	}
	return page[at : at+strings.Index(page[at:], "</tr>")]
}

// viewRowOf gives the row of the Views page of a view of a host.
func viewRowOf(t *testing.T, page, host, kind string) string {
	t.Helper()
	at := strings.Index(page, `<td data-label="Kind" class="mono"><a href="/`+host+`/views/`+kind+`"`)
	if at < 0 {
		t.Fatalf("the page has no row of view %s on host %s", kind, host)
	}
	return page[at : at+strings.Index(page[at:], "</tr>")]
}

func TestKindsListsTheKindsOfEveryHost(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/local/kinds", http.StatusOK)

	contains(t, page, "<h1>Kinds</h1>", "Kinds on all hosts")
	contains(t, kindRowOf(t, page, "rea", "code"), `<td data-label="Host" class="mono">rea`, "/lab/&lt;project&gt;/mcp", "yes")
	contains(t, kindRowOf(t, page, "local", "notes"), "/lab/notes/mcp", "- no")
}

func TestKindsShowTheDetailsOfTheKindThatTheQueryNames(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/local/kinds?host=rea&kind=cad", http.StatusOK)

	details := sectionOf(t, page, "details-h")
	contains(t, details, "Details: cad", `<dd class="mono">rea</dd>`, "git, a clone per session", "with "+testmcp.EnvVar+"=serve", "<dd>none</dd>")
}

func TestKindsShowTheDetailsOfTheFirstKindWithoutAGoodQuery(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"no query":        "/local/kinds",
		"an unknown kind": "/local/kinds?host=local&kind=none",
		"another host":    "/local/kinds?host=none&kind=cad",
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)

			page := e.get(path, http.StatusOK)

			contains(t, sectionOf(t, page, "details-h"), "Details: browser", `<dd class="mono">local</dd>`, "<dd>none</dd>")
		})
	}
}

func TestKindsDetailsNameTheEndpointsOfAKind(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	page := e.get("/local/kinds?host=local&kind=code", http.StatusOK)

	contains(t, sectionOf(t, page, "details-h"), "<dt>Endpoints</dt>", "cli", "scratch, a folder per session")
}

func TestKindsOfAPeerListItsOwnAndLinkToTheHub(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/rea/kinds", http.StatusOK)

	contains(t, page, "Kinds on host rea", `href="/local/kinds"`)
	if strings.Contains(page, "?host=local&amp;") {
		t.Error("the Kinds page of a peer lists a kind of the hub, which it cannot know")
	}
}

func TestKindsOfAnUnreachableHostAreLastKnown(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.web.Close()
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	contains(t, kindRowOf(t, hub.get("/local/kinds", http.StatusOK), "rea", "code"), "last known")
}

func TestViewsListTheViewsOfEveryHost(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/local/views", http.StatusOK)

	contains(t, page, "<h1>Views</h1>", "Views on all hosts")
	contains(t, viewRowOf(t, page, "rea", "browser"), `<td data-label="Host" class="mono">rea`, "Open view", "No session")
	contains(t, viewRowOf(t, page, "local", "cad"), "Open render", "On demand")
}

func TestAViewWithASessionIsLive(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.mcp.Open("browser", "")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	row := viewRowOf(t, hub.get("/local/views", http.StatusOK), "rea", "browser")
	contains(t, row, "</span> live</span>", `<td data-label="Sessions">1</td>`)
}

func TestAViewWithADisplayPerSessionCountsTheLiveDisplays(t *testing.T) {
	t.Parallel()
	e := newBareEnv(t, `{"screen":{"capabilities":["view"],"view":{"type":"vnc","url":"https://edge.example/vnc/{session}"},"server":{"command":["/bin/true"]}}}`)

	page := e.get("/local/views", http.StatusOK)

	contains(t, viewRowOf(t, page, "local", "screen"), "None live")
}

func TestViewsOfAPeerListItsOwnAndLinkToTheHub(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/rea/views", http.StatusOK)

	contains(t, page, "Views on host rea", `href="/local/views"`)
	if strings.Contains(page, `href="/local/views/`) {
		t.Error("the Views page of a peer lists a view of the hub, which it cannot know")
	}
}

func TestAnEndpointNamesTheGatewayOfAPeerThatRunsIt(t *testing.T) {
	t.Parallel()
	metrics, _ := fakeMetrics(t, map[string]string{metricUp: samples(sample(`"target":"fw"`, "1"), sample(`"target":"fetch"`, "0")), metricTools: "", metricSeconds: ""})
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: token}
	})
	rea.addProject("fw", "code")
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: rea.web.URL, TokenFile: token}}
		c.Endpoints = &gateway.PortalEndpoints{MetricsURL: metrics.URL}
	})
	hub.portal.PollPeers(t.Context())

	page := hub.get("/endpoints", http.StatusOK)

	contains(t, row(t, page, "fw"), `<td data-label="Gateway" class="mono">rea</td>`, `href="/rea/sessions?project=fw"`)
	contains(t, row(t, page, "fetch"), `<td data-label="Gateway" class="mono">-</td>`)
	contains(t, page, `Endpoints <span class="count tone-danger">2, 1 down</span>`)
}

func TestTheEndpointsHeadCountsWithoutADownPartWhenAllAreUp(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"fetch"`, "1"))

	page := e.get("/endpoints", http.StatusOK)

	contains(t, page, `Endpoints <span class="count tone-neutral">1</span>`)
}

func TestTheEndpointsAPINamesTheGateway(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"app"`, "1"))
	e.addProject("app", "code")

	body := e.get("/api/v1/endpoints", http.StatusOK)

	contains(t, body, `"gateway":"local"`, `"sessions":"/local/sessions?project=app"`)
}

func TestViewsOfAnUnreachableHostAreLastKnown(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.web.Close()
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	page := hub.get("/local/views", http.StatusOK)
	contains(t, viewRowOf(t, page, "rea", "browser"), "last known")
	if strings.Contains(viewRowOf(t, page, "local", "browser"), "last known") {
		t.Error("a view of the hub, which answers, is marked as last known")
	}
}

func TestAViewWithADisplayPerSessionLinksToEachLiveDisplay(t *testing.T) {
	t.Parallel()
	e := newViewEnv(t, `{`+screenKind(t.TempDir())+`}`)
	sid := boundScreen(e)

	page := e.get("/local/views", http.StatusOK)

	contains(t, viewRowOf(t, page, "local", "screen"), "</span> 1 live</span>", `href="/local/views/screen/`+sid+`"`)
}
