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
	"syscall"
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

// putToken writes a token file in the hub's token folder, with mode 0600, and gives its path.
func putToken(t *testing.T, e *env, name, token string) string {
	t.Helper()
	dir := e.cfg.Portal.HostTokenDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// saveHostsFile writes hosts.json in the state folder, as an older gateway or the owner left it.
func saveHostsFile(t *testing.T, e *env, content string) {
	t.Helper()
	if err := os.MkdirAll(e.state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.state, "hosts.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// restartedAs is a new portal of the same gateway, which runs as the user uid, with the portal config that edit
// changes.
func restartedAs(t *testing.T, e *env, uid int, edit func(*gateway.PortalListener)) *env {
	t.Helper()
	cfg, listener := e.cfg, *e.cfg.Portal
	if edit != nil {
		edit(&listener)
	}
	cfg.Portal = &listener
	p, err := New(t.Context(), e.srv, cfg, nil, Options{UID: func() int { return uid }})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(p)
	t.Cleanup(web.Close)
	again := *e
	again.cfg, again.portal, again.web = cfg, p, web
	return &again
}

// bareHub is a hub with one kind that needs no server, for the tests that start it more than once.
func bareHub(t *testing.T) *env {
	t.Helper()
	return newBareEnv(t, `{"notes":{"server":{"command":["/x"]}}}`)
}

// restarted is a new portal of the same gateway and config, as after a restart of the gateway.
func restarted(t *testing.T, e *env) *env {
	t.Helper()
	p, err := New(t.Context(), e.srv, e.cfg, nil, Options{})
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
	putToken(t, hub, "rea", reaToken)

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))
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
	putToken(t, hub, "rea.token", reaToken)

	hub.formTo("/hosts?msg=host-added", "/hosts", url.Values{"name": {"rea"}, "url": {rea.web.URL}, "tokenFile": {"rea.token"}})

	contains(t, hub.get("/rea/api/v1/version", http.StatusOK), `"host":"rea"`)
}

func TestAddedHostsOutliveARestart(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

	again := restarted(t, hub)

	if got := hostNames(t, again)["rea"]; got.URL != "http://192.0.2.14:8102" || got.Managed != "portal" || got.TokenFile != "rea" {
		t.Errorf("after a restart, rea = %+v", got)
	}
}

func TestNoPageOrFileOfThePortalShowsAToken(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	putToken(t, hub, "rea", reaToken)
	putToken(t, hub, "other", otherToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))
	hub.apiTo(http.StatusBadRequest, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: "ftp://x", TokenFile: "other"}))
	hub.formTo("/hosts?msg=host-replaced", "/hosts/rea", url.Values{"url": {"http://192.0.2.14:8102"}, "tokenFile": {"other"}})
	saved := savedHosts(t, hub)

	shown := []string{
		hub.get("/api/v1/hosts", http.StatusOK), hub.get("/hosts", http.StatusOK),
		hub.get("/api/v1/audit", http.StatusOK), hub.get("/local/audit", http.StatusOK), hub.get("/", http.StatusOK), saved,
	}

	for _, body := range shown {
		if strings.Contains(body, reaToken) || strings.Contains(body, otherToken) {
			t.Errorf("a token shows:\n%s", body)
		}
	}
}

// savedHosts gives the hosts as the store keeps them, in JSON.
func savedHosts(t *testing.T, e *env) string {
	t.Helper()
	all, err := hostDocs.ReadAll(t.Context(), e.srv.State(), "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(all)
	return string(b)
}

func TestANewAddressNeedsTheTokenFileAgain(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	newBase, newReads := fakePeer(t, reaToken)
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

	status, reply := hub.api(http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: newBase}))
	hub.portal.PollPeers(t.Context())
	if status != http.StatusBadRequest || !strings.Contains(reply, "a new address needs the token file too") || len(newReads) != 0 {
		t.Errorf("a new address alone = %d %s, %d reads of it: want 400 and no token sent there", status, reply, len(newReads))
	}

	hub.apiTo(http.StatusOK, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: newBase, TokenFile: "rea"}))
	hub.portal.PollPeers(t.Context())
	if len(newReads) != 1 {
		t.Errorf("a new address with its token file: %d reads, want 1", len(newReads))
	}
}

func TestTheReplaceFormDoesNotFillInTheTokenFile(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

	page := hub.get("/hosts", http.StatusOK)
	hub.formTo("/hosts?msg=host-replaced", "/hosts/rea", url.Values{"url": {"http://192.0.2.14:8102"}, "tokenFile": {""}})

	contains(t, page, `value="" placeholder="rea"`)
	if got := hostNames(t, hub)["rea"].TokenFile; got != "rea" {
		t.Errorf("token file after a save of the same address = %q, want rea", got)
	}
}

func TestReplacingAHostsTokenFileSendsItsToken(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, reads := fakePeer(t, otherToken)
	putToken(t, hub, "rea-old", reaToken)
	putToken(t, hub, "rea-new", otherToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea-old"}))
	hub.portal.PollPeers(t.Context())
	contains(t, hub.get("/hosts", http.StatusOK), "Unreachable", "HTTP 403")

	hub.apiTo(http.StatusOK, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{TokenFile: "rea-new"}))
	hub.portal.PollPeers(t.Context())

	if len(reads) != 1 {
		t.Errorf("the peer got %d reads with the new token", len(reads))
	}
	if strings.Contains(hub.get("/hosts", http.StatusOK), "Unreachable") {
		t.Error("the changed host is still unreachable")
	}
}

func TestANewTokenInTheFileIsSentAtTheNextRead(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, reads := fakePeer(t, otherToken)
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))
	putToken(t, hub, "rea", otherToken)

	hub.portal.PollPeers(t.Context())

	if len(reads) != 1 {
		t.Errorf("the peer got %d reads with the token now in the file", len(reads))
	}
}

func TestATokenFileWithAProblemShowsOnTheHostsPageWithoutACall(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		breakIt func(t *testing.T, path string)
		reason  string
	}{
		"gone": {func(t *testing.T, path string) {
			t.Helper()
			mustDo(t, os.Remove(path))
		}, "there is no such file"},
		"readable by others": {func(t *testing.T, path string) {
			t.Helper()
			setMode(t, path, 0o644)
		}, "lets the group or other users use it"},
		"readable by group": {func(t *testing.T, path string) {
			t.Helper()
			setMode(t, path, 0o640)
		}, "lets the group or other users use it"},
		"too short": {func(t *testing.T, path string) {
			t.Helper()
			mustDo(t, os.WriteFile(path, []byte("short\n"), 0o600))
		}, "use at least 16 characters"},
		"a link to a file the group may read": {func(t *testing.T, path string) {
			t.Helper()
			outside := hubToken(t, reaToken)
			setMode(t, outside, 0o640)
			linkTo(t, outside, path)
		}, "lets the group or other users use it"},
		"a link to a named pipe": {func(t *testing.T, path string) {
			t.Helper()
			pipe := filepath.Join(t.TempDir(), "pipe")
			mustDo(t, syscall.Mkfifo(pipe, 0o600))
			linkTo(t, pipe, path)
		}, "not a regular file"},
		"a link to a folder": {func(t *testing.T, path string) {
			t.Helper()
			linkTo(t, t.TempDir(), path)
		}, "not a regular file"},
		"a link to no file": {func(t *testing.T, path string) {
			t.Helper()
			linkTo(t, filepath.Join(t.TempDir(), "gone"), path)
		}, "its link points to no file"},
		"a folder the group may write to": {func(t *testing.T, path string) {
			t.Helper()
			setMode(t, filepath.Dir(path), 0o770)
		}, "lets the group or other users write to it"},
		"a folder": {func(t *testing.T, path string) {
			t.Helper()
			mustDo(t, os.Remove(path))
			mustDo(t, os.Mkdir(path, 0o700))
		}, "not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := bareHub(t)
			base, reads := fakePeer(t, reaToken)
			path := putToken(t, hub, "rea", reaToken)
			hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))
			c.breakIt(t, path)

			hub.portal.PollPeers(t.Context())

			contains(t, hub.get("/hosts", http.StatusOK), "Token file", "token file rea: ", c.reason)
			if len(reads) != 0 {
				t.Errorf("the hub called the peer %d times without a good token", len(reads))
			}
		})
	}
}

func TestAFixedTokenFileShowsAtTheNextRead(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, reads := fakePeer(t, reaToken)
	path := putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))
	setMode(t, path, 0o644)
	hub.portal.PollPeers(t.Context())
	setMode(t, path, 0o600)

	hub.portal.PollPeers(t.Context())

	if len(reads) != 1 {
		t.Errorf("the peer got %d reads after the fix", len(reads))
	}
	contains(t, hub.get("/hosts", http.StatusOK), "Up")
}

func TestAHostWithABadTokenFileAsksTheOwnerToFixIt(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	path := putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))
	mustDo(t, os.Remove(path))
	hub.portal.PollPeers(t.Context())

	overview := hub.get("/", http.StatusOK)
	resp := hub.do(http.MethodGet, "/rea/sessions", nil, nil)

	contains(t, overview, "The hub cannot call host rea", "there is no such file")
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(resp.Body, "Fix its token file on the hub") {
		t.Errorf("GET /rea/sessions = %d\n%s", resp.StatusCode, resp.Body)
	}
}

func TestATokenFileMayBeALink(t *testing.T) {
	t.Parallel()
	for name, target := range map[string]func(t *testing.T, hub *env) string{
		"to a file in the folder": func(t *testing.T, hub *env) string {
			t.Helper()
			putToken(t, hub, "rea-2026", reaToken)
			return "rea-2026"
		},
		// A secrets tool such as sops-nix puts a link to its own folder.
		"to a file outside the folder": func(t *testing.T, _ *env) string {
			t.Helper()
			return hubToken(t, reaToken)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := bareHub(t)
			base, reads := fakePeer(t, reaToken)
			putToken(t, hub, "other", otherToken)
			linkTo(t, target(t, hub), filepath.Join(hub.cfg.Portal.HostTokenDir, "rea"))

			hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))
			hub.portal.PollPeers(t.Context())

			if len(reads) != 1 {
				t.Errorf("the peer got %d reads through the link", len(reads))
			}
		})
	}
}

func TestATokenFileOfAnotherUserIsRefused(t *testing.T) {
	t.Parallel()
	hub := bareHub(t)
	putToken(t, hub, "rea", reaToken)
	// The test's user owns the file, and the gateway runs as another user.
	asOther := restartedAs(t, hub, os.Geteuid()+1, nil)

	status, reply := asOther.api(http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

	if status != http.StatusBadRequest || !strings.Contains(reply, "owns it: the gateway's user") {
		t.Errorf("add = %d %s", status, reply)
	}
}

func TestAnAddWithABadTokenFileIsRefusedWithTheReason(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	dir := hub.cfg.Portal.HostTokenDir
	putToken(t, hub, "open", reaToken)
	setMode(t, filepath.Join(dir, "open"), 0o604)
	putToken(t, hub, "spaced", "a token of enough characters")
	putToken(t, hub, "long", strings.Repeat("t", maxToken+1))
	for name, c := range map[string]struct{ file, reason string }{
		"no such file":         {"gone", "there is no such file"},
		"readable by others":   {"open", "mode 0604"},
		"a space in the token": {"spaced", "no spaces"},
		"a token over limit":   {"long", "at most"},
		"a path":               {"../hosts.json", "give a file name"},
		"a dot first":          {".rea", "give a file name"},
		"upper case":           {"Rea", "give a file name"},
		"no name":              {"", "give a file name"},
		"over 64 characters":   {strings.Repeat("a", 65), "give a file name"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			status, reply := hub.api(http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: c.file}))

			if status != http.StatusBadRequest || !strings.Contains(reply, c.reason) {
				t.Errorf("add with token file %q = %d %s, want 400 with %q", c.file, status, reply, c.reason)
			}
		})
	}
}

func TestATokenFileNameOf64CharactersIsTaken(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	name := "0" + strings.Repeat("a.b_c-", 10) + "xyz"
	putToken(t, hub, name, reaToken)

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: name}))

	if got := hostNames(t, hub)["rea"].TokenFile; got != name {
		t.Errorf("token file = %q", got)
	}
}

func TestRemovingAHostTakesItOffEveryPage(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	base, _ := fakePeer(t, reaToken)
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))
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
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

	hub.formTo("/hosts?msg=name-mismatch", "/hosts/rea/remove", url.Values{"confirm": {"re"}})

	if _, ok := hostNames(t, hub)["rea"]; !ok {
		t.Error("a remove with the wrong name removed the host")
	}
}

func TestHostChangesAreRefused(t *testing.T) {
	t.Parallel()
	hub := hubWithNixPeer(t)
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))
	add := func(name, u string) string { return hostJSON(t, HostChange{Name: name, URL: u, TokenFile: "rea"}) }
	for name, c := range map[string]struct {
		method, path, body string
		status             int
	}{
		"add, the name of a Nix peer":   {http.MethodPost, "/api/v1/hosts", add("kicad", "http://192.0.2.9"), http.StatusConflict},
		"add, the name of a saved host": {http.MethodPost, "/api/v1/hosts", add("rea", "http://192.0.2.9"), http.StatusConflict},
		"add, this host's name":         {http.MethodPost, "/api/v1/hosts", add("local", "http://192.0.2.9"), http.StatusBadRequest},
		"add, a reserved name":          {http.MethodPost, "/api/v1/hosts", add("api", "http://192.0.2.9"), http.StatusBadRequest},
		"add, a bad name":               {http.MethodPost, "/api/v1/hosts", add("Tools", "http://192.0.2.9"), http.StatusBadRequest},
		"add, a bad scheme":             {http.MethodPost, "/api/v1/hosts", add("tools", "ftp://192.0.2.9"), http.StatusBadRequest},
		"add, a user in the url":        {http.MethodPost, "/api/v1/hosts", add("tools", "http://u:p@192.0.2.9"), http.StatusBadRequest},
		"add, an unknown field":         {http.MethodPost, "/api/v1/hosts", `{"name":"tools","port":1}`, http.StatusBadRequest},
		"add, the token itself":         {http.MethodPost, "/api/v1/hosts", `{"name":"tools","url":"http://192.0.2.9","token":"` + reaToken + `"}`, http.StatusBadRequest},
		"replace, no such host":         {http.MethodPut, "/api/v1/hosts/tools", `{"url":"http://192.0.2.9"}`, http.StatusNotFound},
		"replace, a Nix peer":           {http.MethodPut, "/api/v1/hosts/kicad", `{"url":"http://192.0.2.9"}`, http.StatusConflict},
		"replace, nothing given":        {http.MethodPut, "/api/v1/hosts/rea", `{}`, http.StatusBadRequest},
		"replace, a bad url":            {http.MethodPut, "/api/v1/hosts/rea", `{"url":"http://192.0.2.9/path"}`, http.StatusBadRequest},
		"replace, no such token file":   {http.MethodPut, "/api/v1/hosts/rea", `{"tokenFile":"gone"}`, http.StatusBadRequest},
		"replace, a bad token file":     {http.MethodPut, "/api/v1/hosts/rea", `{"tokenFile":"../rea"}`, http.StatusBadRequest},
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
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

	hub.apiTo(http.StatusBadRequest, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: "http://192.0.2.99:8102", TokenFile: "gone"}))

	if got := hostNames(t, hub)["rea"]; got.URL != "http://192.0.2.14:8102" || got.TokenFile != "rea" {
		t.Errorf("after a refused change, rea = %+v", got)
	}
}

func TestAFailedWriteOfTheHostsChangesNothing(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	putToken(t, hub, "rea", reaToken)
	// A closed store makes the save fail.
	if err := hub.srv.State().Close(); err != nil {
		t.Fatal(err)
	}

	hub.apiTo(http.StatusInternalServerError, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

	if _, ok := hostNames(t, hub)["rea"]; ok {
		t.Error("a host whose write failed is live")
	}
}

func TestHostChangesAreAudited(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	putToken(t, hub, "rea", reaToken)
	putToken(t, hub, "rea-new", otherToken)

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))
	hub.apiTo(http.StatusOK, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{URL: "http://192.0.2.15:8102", TokenFile: "rea"}))
	hub.apiTo(http.StatusOK, http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{TokenFile: "rea-new"}))
	hub.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/hosts/rea", "")

	var got []string
	for _, e := range hub.srv.AuditTail(4, nil) {
		got = append(got, e.Actor+" "+e.Action+" "+e.Target+" "+e.Result+" "+e.Detail)
	}
	// The audit tail is newest first.
	want := []string{
		"owner host.remove rea ok ", "owner host.replace rea ok new token file", "owner host.replace rea ok new url", "owner host.create rea ok ",
	}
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

func TestAnAddFormWithAProblemShowsItAgain(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	values := url.Values{"name": {"rea"}, "url": {"http://192.0.2.14"}, "tokenFile": {"rea"}, "csrf": {hub.portal.token(hub.user)}}

	resp := hub.do(http.MethodPost, "/hosts", strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d", resp.StatusCode)
	}
	contains(t, resp.Body, "The host was not added.", "token file rea: there is no token folder", `value="rea"`, `value="http://192.0.2.14"`)
}

func TestAReplaceFormWithAProblemNamesTheHost(t *testing.T) {
	t.Parallel()
	hub := newEnv(t)
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))
	values := url.Values{"url": {"http://192.0.2.14:8102/x"}, "tokenFile": {"rea-next"}, "csrf": {hub.portal.token(hub.user)}}

	resp := hub.do(http.MethodPost, "/hosts/rea", strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": hub.web.URL})

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d", resp.StatusCode)
	}
	contains(t, resp.Body, "Host rea was not changed.", `value="http://192.0.2.14:8102/x"`, `value="rea-next"`)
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
	putToken(t, hub, "rea", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))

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
	saveHostsFile(t, hub, `{"version":2,"hosts":[{"name":"kicad","url":"http://192.0.2.99","tokenFile":"kicad"},
		{"name":"rea","url":"http://192.0.2.14:8102","tokenFile":"rea"}]}`)

	got := hostNames(t, restarted(t, hub))

	if got["kicad"].URL != "http://192.0.2.15:8102" || got["kicad"].Managed != "nix" || got["rea"].Managed != "portal" {
		t.Errorf("hosts = %+v", got)
	}
}

func TestASavedHostWithAMissingTokenFileStaysAfterARestart(t *testing.T) {
	t.Parallel()
	hub := bareHub(t)
	saveHostsFile(t, hub, `{"version":2,"hosts":[{"name":"rea","url":"http://192.0.2.14:8102","tokenFile":"rea"}]}`)

	again := restarted(t, hub)
	again.portal.PollPeers(t.Context())

	contains(t, again.get("/hosts", http.StatusOK), `action="/hosts/rea"`, "token file rea: there is no token folder")
}

func TestAVersion1HostsFileMovesItsTokensToFiles(t *testing.T) {
	t.Parallel()
	hub := bareHub(t)
	base, reads := fakePeer(t, reaToken)
	saveHostsFile(t, hub, `{"version":1,"hosts":[{"name":"rea","url":"`+base+`","token":"`+reaToken+`"}]}`)

	again := restarted(t, hub)

	file := filepath.Join(hub.cfg.Portal.HostTokenDir, "rea")
	token, err := os.ReadFile(file) //nolint:gosec // G304: the test's own folder.
	if err != nil || strings.TrimSpace(string(token)) != reaToken {
		t.Fatalf("token file = %q, %v", token, err)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %v, %v", info.Mode().Perm(), err)
	}
	if saved := savedHosts(t, again); strings.Contains(saved, reaToken) || !strings.Contains(saved, `"tokenFile":"rea"`) {
		t.Errorf("the saved hosts after the move = %s", saved)
	}
	if _, err := os.Stat(filepath.Join(hub.state, "hosts.json.imported")); err != nil {
		t.Errorf("hosts.json is not set aside: %v", err)
	}
	again.portal.PollPeers(t.Context())
	if len(reads) != 1 {
		t.Errorf("the peer got %d reads with the moved token", len(reads))
	}
}

func TestAMoveOfATokenKeepsAFileWithTheSameToken(t *testing.T) {
	t.Parallel()
	hub := bareHub(t)
	putToken(t, hub, "rea", reaToken)
	saveHostsFile(t, hub, `{"version":1,"hosts":[{"name":"rea","url":"http://192.0.2.14:8102","token":"`+reaToken+`"}]}`)

	again := restarted(t, hub)

	if got := hostNames(t, again)["rea"].TokenFile; got != "rea" {
		t.Errorf("token file = %q", got)
	}
}

func TestAMoveOfATokenThatCannotBeDoneStopsThePortal(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		token, file, reason string
	}{
		"a file with another token": {reaToken, otherToken, "another token"},
		"a bad token":               {"short", "", "use at least 16 characters"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := bareHub(t)
			if c.file != "" {
				putToken(t, hub, "rea", c.file)
			}
			saveHostsFile(t, hub, `{"version":1,"hosts":[{"name":"rea","url":"http://192.0.2.14:8102","token":"`+c.token+`"}]}`)

			_, err := New(t.Context(), hub.srv, hub.cfg, nil, Options{})

			if err == nil || !strings.Contains(err.Error(), "move the token of host rea") || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("New = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), reaToken) {
				t.Error("the error shows the token")
			}
		})
	}
}

func TestABrokenHostsFileStopsThePortal(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"not JSON": "{", "a folder": "", "a newer version": `{"version":3,"hosts":[]}`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := bareHub(t)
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

			_, err = New(t.Context(), hub.srv, hub.cfg, nil, Options{})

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
	putToken(t, hub, "rea", reaToken)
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

	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))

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
	putToken(t, hub, "rea", reaToken)
	putToken(t, hub, "other", otherToken)
	var wg sync.WaitGroup

	for i := range 4 {
		wg.Go(func() {
			for range 5 {
				hub.api(http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: base, TokenFile: "rea"}))
				hub.api(http.MethodPut, "/api/v1/hosts/rea", hostJSON(t, HostChange{TokenFile: "other"}))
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

// mustDo ends the test when a step of its arrange part fails.
func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// setMode sets the mode of a token file, also a mode that lets others read it, as a careless owner might.
func setMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	mustDo(t, os.Chmod(path, mode))
}

// linkTo puts a link at path, in the place of what was there, to target.
func linkTo(t *testing.T, target, path string) {
	t.Helper()
	mustDo(t, os.RemoveAll(path))
	mustDo(t, os.Symlink(target, path))
}

func TestANixPeerIsNotSavedWithTheHostsOfThePortal(t *testing.T) {
	t.Parallel()
	hub := hubWithNixPeer(t)
	putToken(t, hub, "rea", reaToken)

	putToken(t, hub, "fw", reaToken)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "rea", URL: "http://192.0.2.14:8102", TokenFile: "rea"}))
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/hosts", hostJSON(t, HostChange{Name: "fw", URL: "http://192.0.2.16:8102", TokenFile: "fw"}))

	if saved := savedHosts(t, hub); strings.Contains(saved, "kicad") || !strings.Contains(saved, `"rea"`) || !strings.Contains(saved, `"fw"`) {
		t.Errorf("the saved hosts = %s", saved)
	}
}
