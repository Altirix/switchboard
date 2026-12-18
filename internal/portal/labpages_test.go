package portal

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// sectionOf gives the part of a page from the heading with the id to the end of its section.
func sectionOf(t *testing.T, page, id string) string {
	t.Helper()
	start := strings.Index(page, `id="`+id+`"`)
	if start < 0 {
		t.Fatalf("the page has no section %s", id)
	}
	end := strings.Index(page[start:], "</section>")
	if end < 0 {
		t.Fatalf("the section %s has no end", id)
	}
	return page[start : start+end]
}

// oldPeer is a peer whose gateway is older than the hub's: its host API gives only the fields that it knows.
func oldPeer(t *testing.T, answer string) *env {
	t.Helper()
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(peer.Close)
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: peer.URL, TokenFile: hubToken(t, "a-hub-token-of-enough-characters")}}
	})
	hub.portal.PollPeers(t.Context())
	return hub
}

func TestOverviewCountsTheSessionsOfEveryHost(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	// Each host has the kinds browser (3) and notes (3), which are projects of their own, and a project of the
	// code kind (2): 8 sessions at most.
	hub.addProject("app", "code")
	rea.addProject("fw", "code")
	hub.mcp.Open("app", "")
	rea.mcp.Open("fw", "")
	rea.mcp.Open("fw", "")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	contains(t, hub.get("/", http.StatusOK), "Sessions, all hosts", "3 of 16", "local 1, rea 2", "2 hosts, 3 sessions, 6 projects")
}

func TestOverviewOfAPortalWithoutPeersCountsItsOwnHost(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	page := e.get("/", http.StatusOK)

	contains(t, page, "1 host, 0 sessions, 2 projects", "0 of 6", "local 0")
}

func TestOverviewListsEachHostWithItsState(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	hosts := sectionOf(t, hub.get("/", http.StatusOK), "hosts-h")

	contains(t, hosts, `href="/local/sessions">local</a>`, "hub", `href="/rea/sessions">rea</a>`, "browser, cad", "Up", `href="/hosts"`)
}

func TestOverviewShowsAHostThatStoppedAnsweringAsUnreachable(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.web.Close()
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	hosts := sectionOf(t, hub.get("/", http.StatusOK), "hosts-h")
	contains(t, hosts, "Unreachable", "browser, cad")
}

func TestOverviewShowsAHostThatNeverAnsweredWithoutValues(t *testing.T) {
	t.Parallel()
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: "http://127.0.0.1:1", TokenFile: hubToken(t, "a-hub-token-of-enough-characters")}}
	})
	hub.portal.PollPeers(t.Context())

	page := hub.get("/", http.StatusOK)

	hosts := sectionOf(t, page, "hosts-h")
	contains(t, hosts, "<td data-label=\"Host\" class=\"mono\">rea", "Unreachable")
	contains(t, page, "local 0")
	if strings.Contains(page, "rea 0") {
		t.Error("the sessions tile counts a host that never answered")
	}
}

func TestOverviewListsTheProjectsOfEveryHost(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.addProject("app", "code")
	rea.addProject("fw", "flaky")
	rea.mcp.Open("fw", "")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	projects := sectionOf(t, hub.get("/", http.StatusOK), "projects-h")
	contains(t, projects, `href="/local/projects/app"`, `href="/rea/projects/fw"`, "1 of 3", "Waiting", "Relay")
}

func TestOverviewShowsAProjectOfAnOlderGatewayWithoutSessions(t *testing.T) {
	t.Parallel()
	hub := oldPeer(t, `{"host":"rea","version":"0.3.0","kinds":["re"],"projects":[{"name":"old","kind":"re"}]}`)

	projects := sectionOf(t, hub.get("/", http.StatusOK), "projects-h")

	contains(t, projects, `href="/rea/projects/old"`, `<td data-label="Sessions">-</td>`, `<td data-label="Relay">-</td>`)
}

func TestHostAPIGivesTheSessionsAndRelayOfEachProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("fw", "flaky")
	e.mcp.Open("fw", "")

	page := e.get("/api/v1/host", http.StatusOK)

	contains(t, page, `{"name":"fw","kind":"flaky","pushes":true,"live":1,"max":3,"relay":{}}`)
}

func TestHostsPageCountsItsGateways(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/hosts", http.StatusOK)

	contains(t, page, `Gateways <span class="count tone-neutral">2</span>`)
}

func TestOverviewCountsTheKindsOfEveryHost(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	// The hub and the peer each have the nine kinds of the test config.
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/", http.StatusOK)

	contains(t, page, `<p class="tile-label">Kinds</p><p class="tile-value">18</p>`)
}

func TestOverviewMarksTheProjectsOfAnUnreachableHostAsLastKnown(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.addProject("fw", "code")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()
	hub.portal.PollPeers(t.Context())
	rea.web.Close()
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	projects := sectionOf(t, hub.get("/", http.StatusOK), "projects-h")
	contains(t, projects, `href="/rea/projects/fw"`, "last known")
	if strings.Contains(strings.Split(projects, `href="/rea/`)[0], "last known") {
		t.Error("a project of the hub, which answers, is marked as last known")
	}
}

func TestOverviewCountsTheParkedSessionsOfAProjectOnAPeer(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.addProject("fw", "flaky")
	sid := rea.mcp.Open("fw", "?branch=agent/x")
	rea.mcp.OK("fw", sid, "whoami", `{}`)
	if !hub.apiTo(http.StatusAccepted, http.MethodPost, "/rea/api/v1/sessions/"+sid+"/end", "") {
		t.FailNow()
	}
	waitEnd(t, rea, sid)
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	projects := sectionOf(t, hub.get("/", http.StatusOK), "projects-h")
	contains(t, projects, `href="/rea/projects/fw"`, "</span> 1 parked")
}
