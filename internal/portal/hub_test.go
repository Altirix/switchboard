package portal

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// hubToken writes a token file and gives its path.
func hubToken(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// hubAndPeer gives a peer "rea" whose hub is at 127.0.0.1, and a hub "local" that shows it.
func hubAndPeer(t *testing.T, hubToken, peerToken string) (hub, rea *env) {
	t.Helper()
	rea = newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: peerToken}
	})
	hub = newEnvWith(t, func(c *gateway.PortalListener) {
		// The peer's mcpBase, from newEnvWith, is under /lab at the edge. The hub takes the path from its own config.
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: rea.web.URL, TokenFile: hubToken, Prefix: "/lab"}}
	})
	hub.portal.PollPeers(t.Context())
	return hub, rea
}

func TestHub(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)

	// The peer answers its hub's address only with the token.
	if resp := rea.do(http.MethodGet, "/rea/sessions", nil, nil); resp.StatusCode != http.StatusForbidden || !strings.Contains(resp.Body, "hub's token") {
		t.Errorf("peer without the token = %d %s", resp.StatusCode, resp.Body)
	}

	contains(t, hub.get("/hosts", http.StatusOK), "<h1>Hosts</h1>", `href="/rea/sessions"`, "Up", `href="/rea/drain"`, "This portal")
	page := hub.get("/rea/sessions", http.StatusOK)
	contains(t, page, "Host rea", `<option value="/local/sessions">local</option>`, `<option value="/rea/sessions" selected>rea</option>`, `href="/hosts"`, `data-events="/rea/api/v1/events"`)
	contains(t, hub.get("/rea/api/v1/version", http.StatusOK), `"host":"rea"`)
	contains(t, hub.get("/local/api/v1/version", http.StatusOK), `"host":"local"`)
	contains(t, hub.get("/rea/api/v1/host", http.StatusOK), `"host":"rea"`, `"kinds":[`)

	// A form through the hub carries the hub's token for the peer's pages, and the peer audits the owner.
	values := url.Values{"confirm": {"rea"}, "csrf": {hub.portal.peerToken(hub.user, hub.portal.peers()["rea"])}}
	resp := hub.do(http.MethodPost, "/rea/drain", strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/rea/drain?msg=draining" {
		t.Fatalf("drain through the hub = %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if !rea.srv.Drained("").Draining || rea.srv.AuditTail(1, nil)[0].Actor != hub.user {
		t.Errorf("the peer did not drain for the owner: %+v", rea.srv.AuditTail(1, nil))
	}
	hub.portal.PollPeers(t.Context())
	contains(t, hub.get("/hosts", http.StatusOK), "Draining")

	// A peer that does not answer: the page says so, the overview lists it, and the hub waits longer.
	rea.web.Close()
	contains(t, hub.get("/rea/sessions", http.StatusBadGateway), "Host rea does not answer")
	hub.portal.peers()["rea"].next = time.Time{}
	hub.portal.PollPeers(t.Context())
	contains(t, hub.get("/hosts", http.StatusOK), "Unreachable")
	contains(t, hub.get("/", http.StatusOK), "Host rea does not answer")
	if pe := hub.portal.peers()["rea"]; pe.wait != 2*peerEvery || pe.due(hub.portal.opt.Now()) {
		t.Errorf("backoff = %s", pe.wait)
	}
}

func TestHubWrongTokenAndName(t *testing.T) {
	t.Parallel()
	hub, _ := hubAndPeer(t, hubToken(t, "a-hub-token-of-enough-characters"), hubToken(t, "another-token-of-enough-characters"))
	contains(t, hub.get("/hosts", http.StatusOK), "Unreachable", "HTTP 403")

	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: token}
	})
	named := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"kicad": {URL: rea.web.URL, TokenFile: token}}
	})
	named.portal.PollPeers(t.Context())
	contains(t, named.get("/hosts", http.StatusOK), "Calls itself rea")
}

func TestAPortalWithoutPeersOffersToAddOne(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	page := e.get("/local/sessions", http.StatusOK)

	contains(t, page, `href="/hosts"`)
	contains(t, e.get("/hosts", http.StatusOK), "This portal", `action="/hosts"`)
}

func TestAPeerHasNoHostsOfItsOwn(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "192.0.2.1", TokenFile: token}
	})
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/hosts", ""},
		{http.MethodGet, "/api/v1/hosts", ""},
		{http.MethodPost, "/api/v1/hosts", `{"name":"x","url":"http://192.0.2.9","tokenFile":"x"}`},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			t.Parallel()

			code, _ := rea.api(c.method, c.path, c.body)

			if code != http.StatusNotFound {
				t.Errorf("%s %s on a peer = %d, want 404", c.method, c.path, code)
			}
		})
	}
}

func TestHubHeadersFromTheEdgeChangeNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	resp := e.do(http.MethodGet, "/local/sessions", nil, map[string]string{HeaderHub: "evil", HeaderHosts: "evil"})
	if strings.Contains(resp.Body, "evil") {
		t.Error("the hub headers count only with the hub's token")
	}
}

func TestHubConfigErrors(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "none")
	short := hubToken(t, "short")
	e := newEnv(t)
	for name, edit := range map[string]func(*gateway.PortalListener){
		"hub token": func(c *gateway.PortalListener) { c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: missing} },
		"peer token": func(c *gateway.PortalListener) {
			c.Peers = map[string]gateway.PortalPeer{"a": {URL: "http://a", TokenFile: short}}
		},
	} {
		cfg := e.cfg
		pl := *cfg.Portal
		edit(&pl)
		cfg.Portal = &pl
		if _, err := New(t.Context(), e.srv, cfg, nil, Options{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestOlder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.2.9", "0.3.0", true}, {"v0.3.0", "0.3.0", false}, {"0.3.1", "0.3.0", false}, {"dev", "0.3.0", false}, {"0.3", "0.3.0", false}, {"0.x.0", "0.3.0", false}} {
		if got := older(c.a, c.b); got != c.want {
			t.Errorf("older(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

func TestHostAPIAgreesWithTheResourcesAPI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for name, kind := range map[string]string{"app": "code", "web": "re"} {
		e.addProject(name, kind)
		sid := e.mcp.Open(name, "")
		e.mcp.OK(name, sid, "whoami", `{}`)
	}
	e.srv.Sample()

	var host HostInfo
	if err := json.Unmarshal([]byte(e.get("/local/api/v1/host", http.StatusOK)), &host); err != nil {
		t.Fatal(err)
	}
	use := resourcesFromAPI(t, e, "24h")

	live, maxSessions := 0, 0
	for _, pr := range use.Projects {
		live += pr.Sessions
		maxSessions += pr.MaxSessions
	}
	if host.Live != live || host.Max != maxSessions || host.Memory != use.Memory || host.CPU != use.CPU {
		t.Errorf("host = %d live of %d, %d bytes, %v cores; resources = %d live of %d, %d bytes, %v cores",
			host.Live, host.Max, host.Memory, host.CPU, live, maxSessions, use.Memory, use.CPU)
	}
}

func TestHubOverviewListsAPeerWithParkedSessions(t *testing.T) {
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
	hub.portal.peers()["rea"].next = time.Time{}

	hub.portal.PollPeers(t.Context())

	contains(t, hub.get("/", http.StatusOK), "Host rea: 1 parked sessions", `href="/rea/sessions?state=parked"`)
}

func TestRunPeersReadsThePeersUntilItsContextEnds(t *testing.T) {
	t.Parallel()
	read := make(chan struct{}, 1)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case read <- struct{}{}:
		default:
		}
		_, _ = w.Write([]byte(`{"host":"rea"}`))
	}))
	t.Cleanup(peer.Close)
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: peer.URL, TokenFile: hubToken(t, "a-hub-token-of-enough-characters")}}
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		hub.portal.RunPeers(ctx)
		close(done)
	}()

	select {
	case <-read:
	case <-done:
		t.Fatal("RunPeers returned without reading the peer")
	}
	cancel()
	<-done
}

func TestHubOverviewIsQuietForAHealthyPeer(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/", http.StatusOK)

	if strings.Contains(page, "Host rea") {
		t.Error("the overview lists a peer that answers and has no parked sessions")
	}
}

func TestHubHostsPageWarnsOfAPeerWhoseRelayDoesNotCall(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	// The peer has a kind with the relay, and no relay calls it.
	hub, _ := hubAndPeer(t, token, token)

	page := hub.get("/hosts", http.StatusOK)

	contains(t, page, "Warning", gateway.CheckRelay)
}

func TestHubHostsPageNamesTheFailedChecksOfAPeerThatIsNotReady(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: token}
	})
	// The peer's state folder is gone before the hub reads it.
	if err := os.RemoveAll(rea.state); err != nil {
		t.Fatal(err)
	}
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: rea.web.URL, TokenFile: token}}
	})
	hub.portal.PollPeers(t.Context())

	page := hub.get("/hosts", http.StatusOK)

	contains(t, page, "Not ready", gateway.CheckState)
}

func TestHostAPIGivesTheFailedReadinessChecks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	var info HostInfo
	if err := json.Unmarshal([]byte(e.get("/api/v1/host", http.StatusOK)), &info); err != nil {
		t.Fatal(err)
	}

	if info.Ready == nil || len(info.Ready.Warnings) != 1 || info.Ready.Warnings[0].Name != gateway.CheckRelay || info.Ready.Warnings[0].OK {
		t.Fatalf("ready = %+v", info.Ready)
	}
}

func TestAnUploadFormReachesAPeerThroughAHubWithoutSamples(t *testing.T) {
	t.Parallel()
	got := make(chan string, 1)
	far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(far.Close)
	hub := newBareEnv(t, `{"notes":{`+server()+`}}`)
	pe := hub.portal.newPeer("rea", far.URL, "", []byte("a-hub-token-of-enough-characters"))
	hub.portal.hosts.peers.Store(&map[string]*peer{"rea": pe})

	resp := hub.do(http.MethodPost, "/rea/samples?project=fw&csrf="+hub.portal.peerToken(hub.user, pe), strings.NewReader("--b\r\nfile"),
		map[string]string{"Content-Type": "multipart/form-data; boundary=b", "Origin": hub.web.URL})

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("upload to a peer = %d %s", resp.StatusCode, resp.Body)
	}
	if body := <-got; body != "--b\r\nfile" {
		t.Errorf("the peer got %q", body)
	}
}
