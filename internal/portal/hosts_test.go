package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// fakePeer is the host API of a peer "rea" that answers only the token. Each read with the token sends on reads.
func fakePeer(t *testing.T, token string) (base string, reads <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{}, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		select {
		case ch <- struct{}{}:
		default:
		}
		_ = json.NewEncoder(w).Encode(HostInfo{VersionInfo: VersionInfo{Host: "rea"}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, ch
}

// hostJSON is the body of an add.
func hostJSON(t *testing.T, c HostChange) string {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// hostNames gives the hosts of the hosts API, by name.
func hostNames(t *testing.T, e *env) map[string]HostEntry {
	t.Helper()
	var list []HostEntry
	if err := json.Unmarshal([]byte(e.get("/api/v1/hosts", http.StatusOK)), &list); err != nil {
		t.Fatal(err)
	}
	out := map[string]HostEntry{}
	for _, h := range list {
		out[h.Name] = h
	}
	return out
}

// restarted is a new portal of the same gateway and config, as after a restart of the gateway.
func restarted(t *testing.T, e *env) *env {
	t.Helper()
	p, err := New(e.srv, e.cfg, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(p)
	t.Cleanup(web.Close)
	again := *e
	again.portal, again.web = p, web
	return &again
}

// hubWithNixPeer is a hub with the Nix peer "kicad", which no test reads.
func hubWithNixPeer(t *testing.T) *env {
	t.Helper()
	token := hubToken(t, "a-nix-token-of-enough-characters")
	return newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"kicad": {URL: "http://192.0.2.15:8102", TokenFile: token}}
	})
}

const (
	reaToken   = "the-rea-token-of-enough-characters"
	otherToken = "another-token-of-enough-characters"
)

func TestAnAddedHostShowsOnTheHostsPage(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, _ := fakePeer(t, reaToken)

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, Token: reaToken}))
	hub.portal.PollPeers(t.Context())

	page := hub.get("/hosts", http.StatusOK)
	contains(t, page, `href="/rea/sessions"`, "Up")
	contains(t, hub.get("/local/sessions", http.StatusOK), `<option value="/rea/sessions">rea</option>`)
}

func TestAnAddedHostIsReachableThroughTheHub(t *testing.T) {
	t.Parallel()
	token := hubToken(t, reaToken)
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: token}
	})
	hub := newEnv(t)

	hub.formTo("/hosts?msg=host-added", "/hosts", url.Values{"name": {"rea"}, "url": {rea.web.URL}, "token": {reaToken}})

	contains(t, hub.get("/rea/api/v1/version", http.StatusOK), `"host":"rea"`)
}

func TestAddedHostsOutliveARestart(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))

	again := restarted(t, hub)

	if got := hostNames(t, again)["rea"]; got.URL != "http://192.0.2.14:8102" || got.Managed != "portal" {
		t.Errorf("after a restart, rea = %+v", got)
	}
}

func TestTheTokenIsNeverShownAgain(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))
	hub.apiTo(http.StatusBadRequest, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: "ftp://x", Token: otherToken}))
	hub.formTo("/hosts?msg=host-replaced", "/hosts/rea", url.Values{"url": {"http://192.0.2.14:8102"}, "token": {otherToken}})

	shown := []string{
		hub.get("/api/v1/hosts", http.StatusOK), hub.get("/hosts", http.StatusOK),
		hub.get("/api/v1/audit", http.StatusOK), hub.get("/local/audit", http.StatusOK), hub.get("/", http.StatusOK),
	}

	for _, body := range shown {
		if strings.Contains(body, reaToken) || strings.Contains(body, otherToken) {
			t.Errorf("a token shows:\n%s", body)
		}
	}
}

func TestTheHostsFileIsOnlyTheGatewaysToRead(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))

	info, err := os.Stat(filepath.Join(hub.state, "hosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("hosts.json has mode %o, want 0600", info.Mode().Perm())
	}
}

func TestReplacingAHostWithoutATokenKeepsItsToken(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	_, oldReads := fakePeer(t, reaToken)
	newBase, newReads := fakePeer(t, reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))

	hub.formTo("/hosts?msg=host-replaced", "/hosts/rea", url.Values{"url": {newBase}, "token": {""}})
	hub.portal.PollPeers(t.Context())

	if len(newReads) != 1 || len(oldReads) != 0 {
		t.Errorf("reads with the kept token: new address %d, old address %d", len(newReads), len(oldReads))
	}
}

func TestReplacingAHostsTokenSendsTheNewOne(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, reads := fakePeer(t, otherToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, Token: reaToken}))
	hub.portal.PollPeers(t.Context())
	contains(t, hub.get("/hosts", http.StatusOK), "Unreachable", "HTTP 403")

	hub.apiTo(http.StatusOK, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{Token: otherToken}))
	hub.portal.PollPeers(t.Context())

	if len(reads) != 1 {
		t.Errorf("the peer got %d reads with the new token", len(reads))
	}
	if strings.Contains(hub.get("/hosts", http.StatusOK), "Unreachable") {
		t.Error("the changed host is still unreachable")
	}
}

func TestRemovingAHostTakesItOffEveryPage(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, _ := fakePeer(t, reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, Token: reaToken}))
	hub.portal.PollPeers(t.Context())

	hub.formTo("/hosts?msg=host-removed", "/hosts/rea/remove", url.Values{"confirm": {"rea"}})

	for _, path := range []string{"/hosts", "/local/sessions", "/"} {
		if strings.Contains(hub.get(path, http.StatusOK), "/rea/") {
			t.Errorf("%s still links to the removed host", path)
		}
	}
	hub.get("/rea/sessions", http.StatusNotFound)
	if _, ok := hostNames(t, restarted(t, hub))["rea"]; ok {
		t.Error("the removed host is back after a restart")
	}
}

func TestRemovingAHostNeedsItsNameTyped(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))

	hub.formTo("/hosts?msg=name-mismatch", "/hosts/rea/remove", url.Values{"confirm": {"re"}})

	if _, ok := hostNames(t, hub)["rea"]; !ok {
		t.Error("a remove with the wrong name removed the host")
	}
}

func TestHostChangesAreRefused(t *testing.T) {
	t.Parallel()
	hub := hubWithNixPeer(t)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))
	add := func(name, u, token string) string { return hostJSON(t, HostChange{Name: name, URL: u, Token: token}) }
	for name, c := range map[string]struct {
		method, path, body string
		status             int
	}{
		"add, the name of a Nix peer":   {http.MethodPost, "/api/v1/hosts", add("kicad", "http://192.0.2.9", reaToken), http.StatusConflict},
		"add, the name of a saved host": {http.MethodPost, "/api/v1/hosts", add("rea", "http://192.0.2.9", reaToken), http.StatusConflict},
		"add, this host's name":         {http.MethodPost, "/api/v1/hosts", add("local", "http://192.0.2.9", reaToken), http.StatusBadRequest},
		"add, a reserved name":          {http.MethodPost, "/api/v1/hosts", add("api", "http://192.0.2.9", reaToken), http.StatusBadRequest},
		"add, a bad name":               {http.MethodPost, "/api/v1/hosts", add("Tools", "http://192.0.2.9", reaToken), http.StatusBadRequest},
		"add, a bad scheme":             {http.MethodPost, "/api/v1/hosts", add("tools", "ftp://192.0.2.9", reaToken), http.StatusBadRequest},
		"add, a user in the url":        {http.MethodPost, "/api/v1/hosts", add("tools", "http://u:p@192.0.2.9", reaToken), http.StatusBadRequest},
		"add, a short token":            {http.MethodPost, "/api/v1/hosts", add("tools", "http://192.0.2.9", "short"), http.StatusBadRequest},
		"add, a token with a space":     {http.MethodPost, "/api/v1/hosts", add("tools", "http://192.0.2.9", "a token of enough characters"), http.StatusBadRequest},
		"add, a token over the limit":   {http.MethodPost, "/api/v1/hosts", add("tools", "http://192.0.2.9", strings.Repeat("t", maxToken+1)), http.StatusBadRequest},
		"add, an unknown field":         {http.MethodPost, "/api/v1/hosts", `{"name":"tools","port":1}`, http.StatusBadRequest},
		"replace, no such host":         {http.MethodPut, "/api/v1/hosts/tools", `{"url":"http://192.0.2.9"}`, http.StatusNotFound},
		"replace, a Nix peer":           {http.MethodPut, "/api/v1/hosts/kicad", `{"url":"http://192.0.2.9"}`, http.StatusConflict},
		"replace, nothing given":        {http.MethodPut, "/api/v1/hosts/rea", `{}`, http.StatusBadRequest},
		"replace, a bad url":            {http.MethodPut, "/api/v1/hosts/rea", `{"url":"http://192.0.2.9/path"}`, http.StatusBadRequest},
		"replace, a short token":        {http.MethodPut, "/api/v1/hosts/rea", `{"token":"short"}`, http.StatusBadRequest},
		"replace, a bad body":           {http.MethodPut, "/api/v1/hosts/rea", `{"name":`, http.StatusBadRequest},
		"remove, no such host":          {http.MethodDelete, "/api/v1/hosts/tools", "", http.StatusNotFound},
		"remove, a Nix peer":            {http.MethodDelete, "/api/v1/hosts/kicad", "", http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, reply := hub.api(c.method, c.path, c.body)

			if got != c.status {
				t.Errorf("%s %s = %d, want %d: %s", c.method, c.path, got, c.status, reply)
			}
		})
	}
}

func TestARefusedChangeLeavesTheHostAsItWas(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))

	hub.apiTo(http.StatusBadRequest, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: "http://192.0.2.99:8102", Token: "short"}))

	if got := hostNames(t, hub)["rea"].URL; got != "http://192.0.2.14:8102" {
		t.Errorf("after a refused change, rea is at %s", got)
	}
}

func TestAFailedWriteOfTheHostsChangesNothing(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	// A folder in the place of hosts.json makes its write fail.
	if err := os.MkdirAll(filepath.Join(hub.state, "hosts.json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}

	hub.apiTo(http.StatusInternalServerError, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))

	if _, ok := hostNames(t, hub)["rea"]; ok {
		t.Error("a host whose write failed is live")
	}
}

func TestHostChangesAreAudited(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))
	hub.apiTo(http.StatusOK, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: "http://192.0.2.15:8102"}))
	hub.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/hosts/rea", "")

	var got []string
	for _, e := range hub.srv.AuditTail(3, nil) {
		got = append(got, e.Actor+" "+e.Action+" "+e.Target+" "+e.Result+" "+e.Detail)
	}
	// The audit tail is newest first.
	want := []string{"owner host.remove rea ok ", "owner host.replace rea ok new url", "owner host.create rea ok "}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestARefusedHostChangeIsAuditedWithItsReason(t *testing.T) {
	t.Parallel()
	hub := hubWithNixPeer(t)

	hub.apiTo(http.StatusConflict, http.MethodDelete, "/api/v1/hosts/kicad", "")

	e := hub.srv.AuditTail(1, nil)[0]
	if e.Action != "host.remove" || e.Target != "kicad" || e.Result != "refused" || !strings.Contains(e.Detail, "Nix") {
		t.Errorf("audit = %+v", e)
	}
}

func TestAnAddFormWithAProblemShowsItWithoutTheToken(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	values := url.Values{"name": {"rea"}, "url": {"ftp://192.0.2.14"}, "token": {reaToken}, "csrf": {hub.portal.token(hub.user)}}

	resp := hub.do(http.MethodPost, "/hosts", strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d", resp.StatusCode)
	}
	contains(t, resp.Body, "The host was not added.", "url must be http or https", `value="rea"`, `value="ftp://192.0.2.14"`)
	if strings.Contains(resp.Body, reaToken) {
		t.Error("the page shows the token again")
	}
}

func TestAReplaceFormWithAProblemNamesTheHost(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))
	values := url.Values{"url": {"http://192.0.2.14:8102/x"}, "csrf": {hub.portal.token(hub.user)}}

	resp := hub.do(http.MethodPost, "/hosts/rea", strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d", resp.StatusCode)
	}
	contains(t, resp.Body, "Host rea was not changed.", `value="http://192.0.2.14:8102/x"`)
}

func TestHostFormsForAHostThatIsNotThere(t *testing.T) {
	t.Parallel()
	hub := hubWithNixPeer(t)
	for name, c := range map[string]struct {
		path   string
		values url.Values
		want   string
	}{
		"replace, gone":     {"/hosts/rea", url.Values{"url": {"http://192.0.2.9"}}, "/hosts?msg=not-found"},
		"remove, gone":      {"/hosts/rea/remove", url.Values{"confirm": {"rea"}}, "/hosts?msg=not-found"},
		"remove, Nix peer":  {"/hosts/kicad/remove", url.Values{"confirm": {"kicad"}}, "/hosts?msg=refused"},
		"replace, Nix peer": {"/hosts/kicad", url.Values{"url": {"http://192.0.2.9"}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, loc := hub.form(c.path, c.values)

			if loc != c.want {
				t.Errorf("POST %s = %q, want %q", c.path, loc, c.want)
			}
		})
	}
}

func TestOnlyHostsAddedInThePortalHaveForms(t *testing.T) {
	t.Parallel()
	hub := hubWithNixPeer(t)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", Token: reaToken}))

	page := hub.get("/hosts", http.StatusOK)

	contains(t, page, `action="/hosts/rea"`, `action="/hosts/rea/remove"`, "Managed by Nix")
	if strings.Contains(page, `action="/hosts/kicad`) {
		t.Error("a Nix peer has a form")
	}
	if got := hostNames(t, hub); got["kicad"].Managed != "nix" || got["rea"].Managed != "portal" {
		t.Errorf("hosts = %+v", got)
	}
}

func TestASavedHostWithTheNameOfANixPeerIsLeftOut(t *testing.T) {
	t.Parallel()
	hub := hubWithNixPeer(t)
	saved := `{"version":1,"hosts":[{"name":"kicad","url":"http://192.0.2.99","token":"` + reaToken + `"},
		{"name":"rea","url":"http://192.0.2.14:8102","token":"` + reaToken + `"}]}`
	if err := os.MkdirAll(hub.state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hub.state, "hosts.json"), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}

	got := hostNames(t, restarted(t, hub))

	if got["kicad"].URL != "http://192.0.2.15:8102" || got["kicad"].Managed != "nix" || got["rea"].Managed != "portal" {
		t.Errorf("hosts = %+v", got)
	}
}

func TestABrokenHostsFileStopsThePortal(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"not JSON": "{", "a folder": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := newBareEnv(t, `{"notes":{"server":{"command":["/x"]}}}`)
			path := filepath.Join(hub.state, "hosts.json")
			var err error
			if content == "" {
				err = os.Mkdir(path, 0o700)
			} else {
				err = os.WriteFile(path, []byte(content), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}

			_, err = New(hub.srv, hub.cfg, nil, Options{})

			if err == nil || !strings.Contains(err.Error(), "portal hosts") {
				t.Errorf("New = %v", err)
			}
		})
	}
}

func TestRunPeersReadsAnAddedHostAtOnce(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, reads := fakePeer(t, reaToken)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		hub.portal.RunPeers(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, Token: reaToken}))

	select {
	case <-reads:
	case <-time.After(peerEvery / 3):
		t.Error("RunPeers did not read the added host before its next tick")
	}
}

func TestHostChangesRaceNoReader(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, _ := fakePeer(t, reaToken)
	var wg sync.WaitGroup

	for i := range 4 {
		wg.Go(func() {
			for range 5 {
				hub.api(http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, Token: reaToken}))
				hub.api(http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{Token: otherToken}))
				hub.api(http.MethodDelete, "/api/v1/hosts/rea", "")
			}
		})
		wg.Go(func() {
			for range 5 {
				hub.portal.PollPeers(t.Context())
				hub.do(http.MethodGet, "/hosts", nil, nil)
				hub.do(http.MethodGet, []string{"/rea/sessions", "/", "/local/sessions", "/api/v1/hosts"}[i], nil, nil)
			}
		})
	}
	wg.Wait()

	if _, ok := hostNames(t, hub)["rea"]; ok {
		t.Error("each add was removed, but rea is still there")
	}
}
