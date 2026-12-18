package portal

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// sessionRowOf gives the table row of a page that holds the text.
func sessionRowOf(t *testing.T, page, text string) string {
	t.Helper()
	at := strings.Index(page, text)
	if at < 0 {
		t.Fatalf("the page does not hold %q", text)
	}
	start := strings.LastIndex(page[:at], "<tr")
	end := strings.Index(page[at:], "</tr>")
	return page[start : at+end]
}

func TestAllSessionsListsTheSessionsOfEveryHost(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.addProject("app", "code")
	rea.addProject("fw", "code")
	mine, theirs := hub.mcp.Open("app", ""), rea.mcp.Open("fw", "")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()
	hub.portal.PollPeers(t.Context())

	page := hub.get("/sessions", http.StatusOK)

	contains(t, page, "All hosts", "2 sessions on 2 hosts, parked first")
	contains(t, sessionRowOf(t, page, mine), `<td data-label="Host" class="mono">local`, `href="/local/sessions/`+mine+`"`)
	contains(t, sessionRowOf(t, page, theirs), `<td data-label="Host" class="mono">rea`, `href="/rea/sessions/`+theirs+`"`)
}

func TestAllSessionsSendsActionsOnlyForTheHubsOwnSessions(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.addProject("app", "code")
	rea.addProject("fw", "code")
	mine, theirs := hub.mcp.Open("app", ""), rea.mcp.Open("fw", "")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()
	hub.portal.PollPeers(t.Context())

	page := hub.get("/sessions", http.StatusOK)

	contains(t, sessionRowOf(t, page, mine), `action="/local/sessions/`+mine+`/end"`)
	if row := sessionRowOf(t, page, theirs); strings.Contains(row, "<form") || !strings.Contains(row, "Details") {
		t.Error("a session of a peer has a form of the hub, which the peer refuses, or no link to its own page")
	}
}

func TestAllSessionsKeepsTheSessionsOfAnUnreachableHostAsLastKnown(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.addProject("fw", "code")
	theirs := rea.mcp.Open("fw", "")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()
	hub.portal.PollPeers(t.Context())
	rea.web.Close()
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	contains(t, sessionRowOf(t, hub.get("/sessions", http.StatusOK), theirs), "last known")
}

func TestHostSessionsListOnlyThatHostWithItsChipCurrent(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.addProject("app", "code")
	rea.addProject("fw", "code")
	mine, theirs := hub.mcp.Open("app", ""), rea.mcp.Open("fw", "")

	page := hub.get("/rea/sessions", http.StatusOK)

	contains(t, page, theirs, "Host rea", `<a class="chip" href="/rea/sessions" aria-current="true">rea</a>`, `<a class="chip" href="/sessions">All hosts</a>`)
	if strings.Contains(page, mine) {
		t.Error("the page of one host lists a session of another host")
	}
}

func TestAllSessionsFilterByStateAndProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	e.addProject("other", "code")
	sid, otherSid := e.mcp.Open("app", ""), e.mcp.Open("other", "")
	e.mcp.OK("app", sid, "whoami", `{}`)

	page := e.get("/sessions?project=app&state=active", http.StatusOK)

	contains(t, page, sid, "1 session on 1 host of project app", `aria-label="Project app: show all projects"`)
	if strings.Contains(page, otherSid) {
		t.Error("the project filter keeps a session of another project")
	}
	contains(t, e.get("/sessions?state=parked", http.StatusOK), "No session matches the filter.")
}

func TestAllSessionsOfALabWithoutSessionsSaysSo(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	page := e.get("/sessions", http.StatusOK)

	contains(t, page, "No sessions.", "0 sessions on 1 host")
}

func TestAPeerSendsItsSessionsPageOfAllHostsToItsOwnHost(t *testing.T) {
	t.Parallel()
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "192.0.2.1", TokenFile: hubToken(t, "a-hub-token-of-enough-characters")}
	})

	loc := rea.do(http.MethodGet, "/sessions?state=idle", nil, nil).Header.Get("Location")

	if loc != "/rea/sessions?state=idle" {
		t.Errorf("/sessions on a peer = %q, want its own host's page", loc)
	}
}

func TestSessionsShowTheUnitsAndTheLeadOfASessionOnAPeer(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.addProject("hw", "eda")
	// The peer answers the hub's address only with the hub's token, so the owner's changes go through the hub.
	if resp := hub.do(http.MethodPut, "/rea/api/v1/projects/hw/samples/fw.bin", strings.NewReader("firmware"), map[string]string{HeaderRequest: "1"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %s", resp.StatusCode, resp.Body)
	}
	holder, idle := rea.mcp.Open("hw", ""), rea.mcp.Open("hw", "")
	rea.mcp.OK("hw", holder, "claim_unit", `{"unit":"sample:fw.bin"}`)
	code, body := hub.api(http.MethodPost, "/rea/api/v1/sessions/"+holder+"/lead", "")
	if code >= 300 {
		t.Fatalf("make lead = %d %s", code, body)
	}
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()
	hub.portal.PollPeers(t.Context())

	page := hub.get("/sessions", http.StatusOK)

	contains(t, sessionRowOf(t, page, holder), `<td data-label="Unit">sample:fw.bin</td>`, `<span class="tag">Lead</span>`)
	contains(t, sessionRowOf(t, page, idle), `<td data-label="Unit">(none)</td>`)
	if strings.Contains(sessionRowOf(t, page, idle), "Lead") {
		t.Error("a session that is not the lead has the Lead tag")
	}
}

func TestSessionsShowNoUnitForAKindWithoutUnits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")

	page := e.get("/local/sessions", http.StatusOK)

	contains(t, sessionRowOf(t, page, sid), `<td data-label="Unit">-</td>`)
}

func TestSessionsShowTheMemoryOfEachSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.srv.Sample()

	page := e.get("/local/sessions", http.StatusOK)

	use := e.srv.Use()
	if len(use) != 1 || use[0].Memory == 0 {
		t.Fatalf("the meter gives %+v", use)
	}
	contains(t, sessionRowOf(t, page, sid), `<td data-label="Mem" class="right nowrap">`+size(use[0].Memory)+`</td>`)
}
