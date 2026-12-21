package portal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/authz"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/state"
)

// testProfiles are the profiles of the scope tests: one that reads the web, one that reaches data, and one with
// neither.
var testProfiles = map[string]gateway.Profile{
	"web":   {Description: "Fetch pages", Paths: []string{"/web/"}, Web: true},
	"parts": {Description: "Parts stock", Paths: []string{"/parts/*/mcp"}, Data: true},
	"docs":  {Description: "Datasheets", Paths: []string{"/docs/"}},
}

// scopeEnvWith is newEnv with profiles.
func scopeEnvWith(t *testing.T, profiles map[string]gateway.Profile) *env {
	t.Helper()
	return newEnvWith(t, func(c *gateway.PortalListener) { c.Profiles = profiles })
}

// newProject adds a project through the API and gives the answer.
func (e *env) newProject(name, kind string) ProjectCreated {
	e.t.Helper()
	status, body := e.api(http.MethodPost, "/api/v1/projects", `{"name":"`+name+`","kind":"`+kind+`"}`)
	if status != http.StatusCreated {
		e.t.Fatalf("add project %s = %d %s", name, status, body)
	}
	var created ProjectCreated
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		e.t.Fatal(err)
	}
	return created
}

// newScope adds a scope through the API and gives its key.
func (e *env) newScope(body string) string {
	e.t.Helper()
	status, reply := e.api(http.MethodPost, "/api/v1/scopes", body)
	if status != http.StatusCreated {
		e.t.Fatalf("add scope %s = %d %s", body, status, reply)
	}
	var ns authz.Issued
	if err := json.Unmarshal([]byte(reply), &ns); err != nil {
		e.t.Fatal(err)
	}
	return ns.Key
}

// check asks the edge's check about a key and a path. It sends no signed-in user, as the edge's check does not.
func (e *env) check(key, path string) reply {
	e.t.Helper()
	saved := e.user
	e.user = ""
	defer func() { e.user = saved }()
	h := map[string]string{authz.HeaderOriginalURI: path}
	if key != "" {
		h["Authorization"] = "Bearer " + key
	}
	return e.do(http.MethodGet, authz.CheckPath, nil, h)
}

func checkIs(t *testing.T, r reply, status int) {
	t.Helper()
	if r.StatusCode != status {
		t.Errorf("check = %d %s, want %d", r.StatusCode, r.Body, status)
	}
}

func TestANewProjectGetsAScopeWithAKey(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	created := e.newProject("app", "code")

	if created.Scope == nil || created.Scope.Scope.Name != "app" || !strings.HasPrefix(created.Scope.Key, authz.KeyPrefix) {
		t.Fatalf("created = %+v, want the scope app with a key", created)
	}
	if got := created.Scope.Scope; !slices.Equal(got.Members, []authz.Member{{Host: "local", Project: "app"}}) || !got.Own {
		t.Errorf("scope = %+v, want the project's own scope with only app", got)
	}
}

// scopeDocs is the collection of the scopes in the store, as internal/authz names it.
const scopeDocs state.Coll[authz.Scope] = "scopes"

func TestTheHubKeepsNoKey(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := e.newProject("app", "code").Scope.Key

	all, err := scopeDocs.ReadAll(t.Context(), e.srv.State(), "")
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := json.Marshal(all)
	for where, text := range map[string]string{
		"the store": string(stored), "the API": e.get("/api/v1/scopes", http.StatusOK), "the audit": e.get("/api/v1/audit", http.StatusOK),
		"the scope page": e.get("/scopes/app", http.StatusOK),
	} {
		if strings.Contains(text, key) || strings.Contains(text, key[len(authz.KeyPrefix):]) {
			t.Errorf("%s holds the key", where)
		}
	}
}

func TestTheStoreOfTheScopesIsForTheGatewayOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.newProject("app", "code")

	fi, err := os.Stat(filepath.Join(e.state, "state.db"))

	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("state.db = %v, %v, want mode 0600", fi, err)
	}
}

func TestTheCheckOpensTheScopesProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := e.newProject("app", "code").Scope.Key

	for _, path := range []string{"/lab/app/mcp", "/lab/app/mcp?branch=agent/x", "/lab/app/cli/mcp"} {
		r := e.check(key, path)

		checkIs(t, r, http.StatusOK)
		if got := r.Header.Get(gateway.HeaderScope); got != "app" {
			t.Errorf("%s: scope header = %q, want app", path, got)
		}
	}
}

func TestTheCheckRefusesAGoodKeyOnAnotherPath(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := e.newProject("app", "code").Scope.Key
	e.newProject("other", "code")

	for _, path := range []string{"/lab/other/mcp", "/lab/other/cli/mcp", "/lab/app", "/lab/app/../other/mcp", "/lab/app/%2e%2e/other/mcp", "/lab//app/mcp", "/lab/app//mcp", `/lab/app/mcp\..\..\code`, "/lab/app/mcp%00", "/lab/app/%zz", "", "/docs/x"} {
		checkIs(t, e.check(key, path), http.StatusForbidden)
	}
}

func TestTheCheckRefusesNoKeyOrABadKeyTheSameForEachPath(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := e.newProject("app", "code").Scope.Key
	bad := authz.KeyPrefix + strings.Repeat("A", len(key)-len(authz.KeyPrefix))

	var bodies []string
	for _, k := range []string{"", bad, "not-a-key", key[:len(key)-1]} {
		for _, path := range []string{"/lab/app/mcp", "/lab/none/mcp"} {
			r := e.check(k, path)
			checkIs(t, r, http.StatusUnauthorized)
			bodies = append(bodies, r.Body)
		}
	}

	if kinds := slices.Compact(bodies); len(kinds) != 1 {
		t.Errorf("the refusals differ: %q", kinds)
	}
}

func TestTheCheckTakesTheKeyFromTheConfiguredHeader(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, func(c *gateway.PortalListener) { c.KeyHeader = "X-Scope-Key" })
	key := e.newProject("app", "code").Scope.Key
	e.user = ""

	inOther := e.do(http.MethodGet, authz.CheckPath, nil, map[string]string{authz.HeaderOriginalURI: "/lab/app/mcp", "X-Scope-Key": key})
	inAuthorization := e.do(http.MethodGet, authz.CheckPath, nil, map[string]string{authz.HeaderOriginalURI: "/lab/app/mcp", "Authorization": "Bearer " + key})

	checkIs(t, inOther, http.StatusOK)
	checkIs(t, inAuthorization, http.StatusUnauthorized)
}

func TestTheCheckAnswersOnlyTheEdge(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := e.newProject("app", "code").Scope.Key
	r := httptestRequest("192.0.2.9:1234")
	r.URL.Path = authz.CheckPath
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set(authz.HeaderOriginalURI, "/lab/app/mcp")
	w := httptest.NewRecorder()

	e.portal.ServeHTTP(w, r)

	if w.Code != http.StatusForbidden || w.Header().Get(gateway.HeaderScope) != "" {
		t.Errorf("check from outside the edge = %d %v", w.Code, w.Header())
	}
}

func TestAPeerHasNoCheck(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "192.0.2.1", TokenFile: token}
	})

	r := rea.do(http.MethodGet, authz.CheckPath, nil, map[string]string{authz.HeaderOriginalURI: "/lab/app/mcp"})

	if r.StatusCode != http.StatusNotFound || r.Header.Get(gateway.HeaderScope) != "" {
		t.Errorf("check on a peer = %d %s, want 404", r.StatusCode, r.Body)
	}
}

func TestANewKeyStopsTheOldOneAtOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	old := e.newProject("app", "code").Scope.Key

	status, body := e.api(http.MethodPost, "/api/v1/scopes/app/rotate", "")

	var ns authz.Issued
	if status != http.StatusCreated || json.Unmarshal([]byte(body), &ns) != nil {
		t.Fatalf("rotate = %d %s", status, body)
	}
	checkIs(t, e.check(old, "/lab/app/mcp"), http.StatusUnauthorized)
	checkIs(t, e.check(ns.Key, "/lab/app/mcp"), http.StatusOK)
}

func TestARemovedScopesKeyStopsAtOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	key := e.newProject("app", "code").Scope.Key

	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/scopes/app", "")

	checkIs(t, e.check(key, "/lab/app/mcp"), http.StatusUnauthorized)
	if got := e.srv.HeldScopes(); len(got) != 0 {
		t.Errorf("the gateway still holds %v", got)
	}
}

func TestAScopeHoldsSeveralProjectsAndProfiles(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("board", "code")
	e.newProject("fw", "code")

	key := e.newScope(`{"name":"widget","members":[{"host":"local","project":"board"},{"host":"local","project":"fw"}],"profiles":["docs","parts"]}`)

	for _, path := range []string{"/lab/board/mcp", "/lab/fw/mcp", "/docs/sheet", "/parts/stock/mcp"} {
		checkIs(t, e.check(key, path), http.StatusOK)
	}
	checkIs(t, e.check(key, "/web/x"), http.StatusForbidden)
	contains(t, e.get("/scopes/widget", http.StatusOK), `value="local/board" checked`, `value="parts" checked`, "local/board, local/fw, docs, parts")
	if info := e.get("/api/v1/scopes/widget", http.StatusOK); strings.Contains(info, "problem") {
		t.Errorf("a scope that keeps the rule shows a problem: %s", info)
	}
	if got := e.srv.HeldScopes(); !slices.Equal(got["board"], []string{"board", "widget"}) || !slices.Equal(got["fw"], []string{"fw", "widget"}) {
		t.Errorf("held = %v", got)
	}
}

func TestAScopeCannotMixWebWithGitOrData(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	e.newProject("pusher", "flaky")
	for name, c := range map[string]struct{ body, reason string }{
		"a project that pushes": {`{"name":"s","members":[{"host":"local","project":"pusher"}],"profiles":["web"]}`, "project local/pusher pushes to git"},
		"a data profile":        {`{"name":"s","members":[{"host":"local","project":"app"}],"profiles":["web","parts"]}`, "profile parts reaches your data"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			status, body := e.api(http.MethodPost, "/api/v1/scopes", c.body)

			if status != http.StatusBadRequest || !strings.Contains(body, "cannot mix web reading (profile web)") || !strings.Contains(body, c.reason) {
				t.Errorf("add = %d %s, want a refusal that says %q", status, body, c.reason)
			}
		})
	}
}

func TestAScopeMayTakeWebWithAProjectThatHoldsNoDataAndDoesNotPush(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")

	e.newScope(`{"name":"s","members":[{"host":"local","project":"app"}],"profiles":["web","docs"]}`)
}

func TestAScopeCannotTakeWebForAProjectOfADataKind(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",
		"portal":{"listen":"z","trustedProxies":["127.0.0.1","::1/128"],"profiles":{"web":{"paths":["/web/"],"web":true}}},
		"kinds":{"re":{"projects":true,"data":true,"server":{"command":["/bin/x"]}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(t.Context(), srv, cfg, storecap.NewStore(&cfg, nil), Options{})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(p)
	t.Cleanup(web.Close)
	e := &env{t: t, cfg: cfg, srv: srv, portal: p, web: web, state: state, user: "owner"}
	e.newProject("sample", "re")

	status, body := e.api(http.MethodPost, "/api/v1/scopes", `{"name":"s","members":[{"host":"local","project":"sample"}],"profiles":["web"]}`)

	if status != http.StatusBadRequest || !strings.Contains(body, "project local/sample holds your data") {
		t.Errorf("add = %d %s", status, body)
	}
}

func TestAScopeRefusesWhatTheHubDoesNotKnow(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	for name, body := range map[string]string{
		"an unknown profile": `{"name":"s","members":[{"host":"local","project":"app"}],"profiles":["nope"]}`,
		"an unknown project": `{"name":"s","members":[{"host":"local","project":"nope"}]}`,
		"an unknown host":    `{"name":"s","members":[{"host":"far","project":"app"}]}`,
		"nothing":            `{"name":"s"}`,
		"a bad name":         `{"name":"S!","members":[{"host":"local","project":"app"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			status, reply := e.api(http.MethodPost, "/api/v1/scopes", body)

			if status != http.StatusBadRequest {
				t.Errorf("add = %d %s, want 400", status, reply)
			}
		})
	}
	e.apiTo(http.StatusConflict, http.MethodPost, "/api/v1/scopes", `{"name":"app","members":[{"host":"local","project":"app"}]}`)
}

// restarted makes a new portal for the same gateway and state folder, with other profiles: a config change.
func (e *env) restarted(profiles map[string]gateway.Profile) *env {
	e.t.Helper()
	cfg := e.cfg
	listener := *cfg.Portal
	listener.Profiles = profiles
	cfg.Portal = &listener
	p, err := New(e.t.Context(), e.srv, cfg, e.portal.store, Options{})
	if err != nil {
		e.t.Fatal(err)
	}
	web := httptest.NewServer(p)
	e.t.Cleanup(web.Close)
	return &env{t: e.t, cfg: cfg, srv: e.srv, portal: p, web: web, state: e.state, user: "owner"}
}

func TestAProfileThatLeftTheConfigIsNotOpened(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	key := e.newScope(`{"name":"s","members":[{"host":"local","project":"app"}],"profiles":["docs"]}`)

	after := e.restarted(map[string]gateway.Profile{"docs2": {Paths: []string{"/docs/"}}})

	checkIs(t, after.check(key, "/docs/x"), http.StatusForbidden)
	checkIs(t, after.check(key, "/lab/app/mcp"), http.StatusOK)
	contains(t, after.get("/scopes/s", http.StatusOK), "Not in the config, so not opened: profile docs.")
}

func TestAConfigChangeThatBreaksTheRuleOpensNoProfile(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("pusher", "flaky")
	key := e.newScope(`{"name":"s","members":[{"host":"local","project":"pusher"}],"profiles":["docs"]}`)
	webDocs := map[string]gateway.Profile{"docs": {Paths: []string{"/docs/"}, Web: true}}

	after := e.restarted(webDocs)

	checkIs(t, after.check(key, "/docs/x"), http.StatusForbidden)
	checkIs(t, after.check(key, "/lab/pusher/mcp"), http.StatusOK)
	contains(t, after.get("/", http.StatusOK), "Scope s does not open all its profiles", "pushes to git")
	contains(t, after.get("/scopes/s", http.StatusOK), "The check opens none of its profiles")
}

func TestARemovedProjectLeavesItsScopes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.newProject("app", "code")
	e.newProject("other", "code")
	e.newScope(`{"name":"both","members":[{"host":"local","project":"app"},{"host":"local","project":"other"}]}`)

	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/projects/app", "")

	var scopes []authz.Info
	if err := json.Unmarshal([]byte(e.get("/api/v1/scopes", http.StatusOK)), &scopes); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		names = append(names, sc.Name)
	}
	if !slices.Equal(names, []string{"both", "other"}) || !slices.Equal(scopes[0].Members, []authz.Member{{Host: "local", Project: "other"}}) {
		t.Errorf("scopes = %+v, want both with only other, and no scope app", scopes)
	}
	contains(t, e.get("/api/v1/audit?action=scope.remove", http.StatusOK), `"target":"app"`, "its project local/app is gone")
	if updates := e.get("/api/v1/audit?action=scope.update", http.StatusOK); strings.Contains(updates, `"target":"other"`) {
		t.Errorf("the scope other, which never held app, was changed: %s", updates)
	}
}

func TestAnOwnersScopeStaysWhenItsLastProjectGoes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.newProject("app", "code")
	e.newScope(`{"name":"mine","members":[{"host":"local","project":"app"}]}`)

	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/projects/app", "")

	contains(t, e.get("/api/v1/scopes/mine", http.StatusOK), `"members":[]`)
	contains(t, e.get("/scopes/mine", http.StatusOK), "<dt>Opens</dt><dd class=\"mono\">Nothing</dd>")
}

func TestANewProjectsScopeTakesTheHostsNameWhenItsOwnIsTaken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.newProject("other", "code")
	e.newScope(`{"name":"app","members":[{"host":"local","project":"other"}]}`)

	created := e.newProject("app", "code")

	if created.Scope == nil || created.Scope.Scope.Name != "local-app" {
		t.Errorf("created = %+v, want the scope local-app", created)
	}
}

func TestARefusedScopeIsInTheAudit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	e.apiTo(http.StatusBadRequest, http.MethodPost, "/api/v1/scopes", `{"name":"s","members":[{"host":"local","project":"none"}]}`)

	contains(t, e.get("/api/v1/audit?action=scope.create", http.StatusOK), `"result":"refused"`, "has no project")
}

func TestScopeChangesAreAudited(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	e.apiTo(http.StatusOK, http.MethodPatch, "/api/v1/scopes/app", `{"profiles":["docs"]}`)
	e.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/scopes/app/rotate", "")

	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/scopes/app", "")

	audit := e.get("/api/v1/audit", http.StatusOK)
	for _, action := range []string{"scope.create", "scope.update", "scope.rotate", "scope.remove"} {
		if !strings.Contains(audit, `"action":"`+action+`"`) {
			t.Errorf("the audit has no %s", action)
		}
	}
}

func TestAScopeChangeKeepsTheRule(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("pusher", "flaky")

	e.apiTo(http.StatusBadRequest, http.MethodPatch, "/api/v1/scopes/pusher", `{"profiles":["web"]}`)

	contains(t, e.get("/api/v1/scopes/pusher", http.StatusOK), `"profiles":[]`)
	e.apiTo(http.StatusBadRequest, http.MethodPatch, "/api/v1/scopes/pusher", `{"name":"renamed"}`)
	e.apiTo(http.StatusNotFound, http.MethodPatch, "/api/v1/scopes/none", `{"profiles":[]}`)
}

func TestScopesThroughThePages(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	e.newProject("pusher", "flaky")

	created := e.do(http.MethodPost, "/scopes", strings.NewReader(url.Values{
		"csrf": {e.portal.token("owner")}, "name": {"pair"},
		"member": {"local/app", "local/pusher"}, "profile": {"docs"},
	}.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	refused := e.do(http.MethodPost, "/scopes/pair/edit", strings.NewReader(url.Values{
		"csrf":   {e.portal.token("owner")},
		"member": {"local/pusher"}, "profile": {"web"},
	}.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})

	if created.StatusCode != http.StatusOK || !strings.Contains(created.Body, "Copy the key now.") || !strings.Contains(created.Body, "https://edge.example/lab/app/mcp") {
		t.Errorf("add = %d", created.StatusCode)
	}
	if refused.StatusCode != http.StatusBadRequest || !strings.Contains(refused.Body, "The scope was not changed.") {
		t.Errorf("a change against the rule = %d", refused.StatusCode)
	}
	e.formTo("/scopes/pair?msg=scope-updated", "/scopes/pair/edit", url.Values{"member": {"local/app"}})
	e.formTo("/scopes/pair?msg=name-mismatch", "/scopes/pair/rotate", url.Values{"confirm": {"wrong"}})
	if rotated := e.do(http.MethodPost, "/scopes/pair/rotate", strings.NewReader(url.Values{
		"csrf": {e.portal.token("owner")}, "confirm": {"pair"},
	}.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}); rotated.StatusCode != http.StatusOK || !strings.Contains(rotated.Body, "A new key for pair.") {
		t.Errorf("rotate = %d, want the page with the new key", rotated.StatusCode)
	}
	e.formTo("/scopes/pair?msg=name-mismatch", "/scopes/pair/remove", url.Values{"confirm": {"wrong"}})
	e.formTo("/scopes?msg=scope-removed", "/scopes/pair/remove", url.Values{"confirm": {"pair"}})
	contains(t, e.get("/scopes/pair", http.StatusNotFound), "That scope does not exist.")
	contains(t, e.get("/scopes", http.StatusOK), `href="/scopes/app"`, "Add a scope")
}

func TestTheScopePageSetsTheSignInUsers(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	form := func(v url.Values) reply {
		v.Set("csrf", e.portal.token("owner"))
		return e.do(http.MethodPost, "/scopes/app/edit", strings.NewReader(v.Encode()),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	}
	contains(t, e.get("/scopes/app", http.StatusOK), "No users. Key only.", "Sign-in users", "Sign-in only: refuse the key")

	e.formTo("/scopes/app?msg=scope-updated", "/scopes/app/edit", url.Values{
		"member": {"local/app"}, "users": {"bob\r\n\r\n alice \n"}, "oauthOnly": {"1"},
	})

	sc, err := e.portal.scopes.Get("app")
	if err != nil || !slices.Equal(sc.Users, []string{"alice", "bob"}) || !sc.OAuthOnly {
		t.Fatalf("scope = %+v, %v; want users alice and bob, sign-in only", sc, err)
	}
	contains(t, e.get("/scopes/app", http.StatusOK), "alice, bob. Key refused.", ">alice\nbob</textarea>", "The check refuses it while Sign-in only is on.")

	// A form without the users field keeps them.
	e.formTo("/scopes/app?msg=scope-updated", "/scopes/app/edit", url.Values{"member": {"local/app"}})
	if sc, _ := e.portal.scopes.Get("app"); len(sc.Users) != 2 || !sc.OAuthOnly {
		t.Errorf("scope after an edit without users = %+v", sc)
	}

	none := form(url.Values{"member": {"local/app"}, "users": {""}, "oauthOnly": {"1"}})
	bad := form(url.Values{"member": {"local/app"}, "users": {"al ice"}})
	rule := form(url.Values{"member": {"local/app"}, "profile": {"web", "parts"}, "users": {"alice"}})

	for name, c := range map[string]struct {
		p         reply
		want, not string
	}{
		"sign-in only without users": {none, `✖ a scope that refuses its key needs at least one user`, "The scope was not changed."},
		"a user with a space":        {bad, `✖ user &#34;al ice&#34;`, "The scope was not changed."},
		"a break of the rule":        {rule, "The scope was not changed.", "✖"},
	} {
		if c.p.StatusCode != http.StatusBadRequest || !strings.Contains(c.p.Body, c.want) || strings.Contains(c.p.Body, c.not) {
			t.Errorf("%s = %d, want %q and not %q", name, c.p.StatusCode, c.want, c.not)
		}
	}
	if !strings.Contains(none.Body, `aria-invalid="true"`) || strings.Contains(rule.Body, `aria-invalid="true"`) {
		t.Errorf("only a users error marks the users field")
	}
}

func TestAProjectAddedThroughTheHubGetsAScope(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)

	status, body := hub.api(http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)

	var created ProjectCreated
	if status != http.StatusCreated || json.Unmarshal([]byte(body), &created) != nil || created.Scope == nil {
		t.Fatalf("add through the hub = %d %s", status, body)
	}
	if got := rea.srv.HeldScopes(); !slices.Equal(got["fw"], []string{"fw"}) {
		t.Errorf("the peer holds %v, want fw in the scope fw", got)
	}
	checkIs(t, hub.check(created.Scope.Key, "/lab/fw/mcp"), http.StatusOK)
}

func TestAPeerCannotOpenThePathOfTheHubsOwnProject(t *testing.T) {
	t.Parallel()
	// Arrange: the peer reports the hub's own prefix, /lab, and a project of the same name as one of the hub's.
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)
	hub.addProject("fw", "code")
	status, body := hub.api(http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)
	var created ProjectCreated
	if status != http.StatusCreated || json.Unmarshal([]byte(body), &created) != nil || created.Scope == nil {
		t.Fatalf("add through the hub = %d %s", status, body)
	}

	// Act
	got := hub.check(created.Scope.Key, "/lab/fw/mcp")

	// Assert
	checkIs(t, got, http.StatusForbidden)
}

func TestAPeerCannotOpenAProfilesPath(t *testing.T) {
	t.Parallel()
	// Arrange: the peer reports the prefix /lab, so its project "x" is at /lab/x/, the path of a profile.
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: token}
	})
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: rea.web.URL, TokenFile: token, Prefix: "/lab"}}
		c.Profiles = map[string]gateway.Profile{"grafana": {Paths: []string{"/lab/x/*"}}}
	})
	hub.portal.PollPeers(t.Context())
	status, body := hub.api(http.MethodPost, "/rea/api/v1/projects", `{"name":"x","kind":"code"}`)
	var created ProjectCreated
	if status != http.StatusCreated || json.Unmarshal([]byte(body), &created) != nil || created.Scope == nil {
		t.Fatalf("add through the hub = %d %s", status, body)
	}

	// Act
	got := hub.check(created.Scope.Key, "/lab/x/mcp")

	// Assert
	checkIs(t, got, http.StatusForbidden)
}

func TestThePeersEdgePathComesFromTheHubsConfig(t *testing.T) {
	t.Parallel()
	// Arrange: the peer reports an mcpBase under /lab, but the hub's config gives it no prefix, so its path is /rea.
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: token}
	})
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: rea.web.URL, TokenFile: token}}
	})
	hub.portal.PollPeers(t.Context())
	status, body := hub.api(http.MethodPost, "/rea/api/v1/projects", `{"name":"grafana","kind":"code"}`)
	var created ProjectCreated
	if status != http.StatusCreated || json.Unmarshal([]byte(body), &created) != nil || created.Scope == nil {
		t.Fatalf("add through the hub = %d %s", status, body)
	}

	// Act
	reported := hub.check(created.Scope.Key, "/lab/grafana/mcp")
	own := hub.check(created.Scope.Key, "/rea/grafana/mcp")

	// Assert
	checkIs(t, reported, http.StatusForbidden)
	checkIs(t, own, http.StatusOK)
}

func TestWhatAPeersKindReadsAndHoldsComesFromTheHubsConfig(t *testing.T) {
	t.Parallel()
	// Arrange: a kind of the hub's config, and one that the config does not name. The peer's config says that notes
	// holds no data.
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "127.0.0.1", TokenFile: token}
	})
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Peers = map[string]gateway.PortalPeer{"rea": {URL: rea.web.URL, TokenFile: token, Kinds: map[string]gateway.PeerKind{
			"code": {Web: true}, "notes": {Data: true}, "browser": {},
		}}}
	})
	rea.addProject("fw", "code")
	rea.addProject("fw2", "re")
	hub.portal.PollPeers(t.Context())
	scope := func(name string, projects ...string) string {
		var members []string
		for _, p := range projects {
			members = append(members, `{"host":"rea","project":"`+p+`"}`)
		}
		return `{"name":"` + name + `","members":[` + strings.Join(members, ",") + `]}`
	}

	// Act and assert
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/scopes", scope("clear", "fw", "browser"))
	hub.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/scopes", scope("alone", "fw2"))
	for name, c := range map[string]struct{ body, want string }{
		"web and data by the hub's config": {scope("s", "fw", "notes"), "project rea/notes holds your data"},
		"a kind the config does not name":  {scope("s", "fw", "fw2"), "set portal.peers.rea.kinds.re"},
	} {
		if status, body := hub.api(http.MethodPost, "/api/v1/scopes", c.body); status != http.StatusBadRequest || !strings.Contains(body, c.want) {
			t.Errorf("%s = %d %s, want 400 with %q", name, status, body, c.want)
		}
	}
}

func TestAProjectAddedThroughTheHubsFormShowsItsKey(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)

	page := hub.peerForm("/rea/projects", url.Values{"name": {"fw"}, "kind": {"code"}})

	if page.StatusCode != http.StatusOK || !strings.Contains(page.Body, "Copy the key now.") || !strings.Contains(page.Body, "on host rea") {
		t.Errorf("add through the hub's form = %d", page.StatusCode)
	}
	contains(t, page.Body, rea.cfg.Portal.MCPBase+"/fw/mcp")
}

func TestAProjectRemovedThroughTheHubLeavesItsScopes(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)

	hub.apiTo(http.StatusNoContent, http.MethodDelete, "/rea/api/v1/projects/fw", "")

	hub.get("/api/v1/scopes/fw", http.StatusNotFound)
	if got := rea.srv.HeldScopes(); len(got) != 0 {
		t.Errorf("the peer holds %v", got)
	}
}

func TestAPeerProjectThatIsGoneLeavesItsScopesAtTheNextRead(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)
	if err := rea.srv.RemoveProject(t.Context(), "fw"); err != nil {
		t.Fatal(err)
	}
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	hub.get("/api/v1/scopes/fw", http.StatusNotFound)
}

func TestAReadOfAPeerLeavesTheProjectsOfOtherHosts(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)
	hub.newProject("board", "code")
	hub.portal.peers()["rea"].next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	hub.get("/api/v1/scopes/board", http.StatusOK)
}

func TestAPeerTakesItsScopesOnlyFromTheHub(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	rea := newEnvWith(t, func(c *gateway.PortalListener) {
		c.Host = "rea"
		c.Hub = &gateway.PortalHub{Address: "192.0.2.1", TokenFile: token}
	})
	rea.addProject("fw", "code")

	rea.apiTo(http.StatusForbidden, http.MethodPut, "/api/v1/scopes/held", `{"fw":["mine"]}`)

	if got := rea.srv.HeldScopes(); len(got) != 0 {
		t.Errorf("held = %v", got)
	}
	rea.get("/scopes", http.StatusNotFound)
}

func TestAnOlderPeerKeepsItsProjectsInTheirScopes(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)
	older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/host" {
			_, _ = w.Write([]byte(`{"host":"rea","version":"0.4.0","kinds":["code"]}`))
			return
		}
		rea.portal.ServeHTTP(w, r)
	}))
	t.Cleanup(older.Close)
	pe := hub.portal.peers()["rea"]
	pe.base, _ = url.Parse(older.URL)
	pe.next = hub.portal.opt.Now()

	hub.portal.PollPeers(t.Context())

	hub.get("/api/v1/scopes/fw", http.StatusOK)
}

func TestAProjectRemovedThroughTheHubsFormLeavesItsScopes(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)

	page := hub.peerForm("/rea/projects/fw/remove", url.Values{"confirm": {"fw"}})

	if page.StatusCode != http.StatusSeeOther {
		t.Errorf("remove through the hub's form = %d", page.StatusCode)
	}
	hub.get("/api/v1/scopes/fw", http.StatusNotFound)
}

func TestAChangeThePeerRefusesLeavesTheScopes(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)

	hub.apiTo(http.StatusBadRequest, http.MethodPost, "/rea/api/v1/projects", `{"name":"gw","kind":"none"}`)
	refusedForm := hub.peerForm("/rea/projects", url.Values{"name": {"hw"}, "kind": {"none"}})
	mismatch := hub.peerForm("/rea/projects/fw/remove", url.Values{"confirm": {"other"}})
	hub.apiTo(http.StatusBadRequest, http.MethodDelete, "/rea/api/v1/projects/none", "")
	hub.apiTo(http.StatusOK, http.MethodPatch, "/rea/api/v1/projects/fw", `{"baseBranch":"dev"}`)
	edited := hub.peerForm("/rea/projects/fw/edit", url.Values{"baseBranch": {"main"}})

	if strings.Contains(refusedForm.Body, "Copy the key now.") {
		t.Error("a refused add through the form shows a key")
	}
	for _, page := range []reply{mismatch, edited} {
		if page.StatusCode != http.StatusSeeOther {
			t.Errorf("change through the hub's form = %d %s", page.StatusCode, page.Body)
		}
	}
	scopes := hub.get("/api/v1/scopes", http.StatusOK)
	contains(t, scopes, `"name":"fw"`)
	for _, name := range []string{"gw", "hw", "none"} {
		if strings.Contains(scopes, `"name":"`+name+`"`) {
			t.Errorf("the hub made a scope %s: %s", name, scopes)
		}
	}
	if got := rea.srv.HeldScopes(); !slices.Equal(got["fw"], []string{"fw"}) {
		t.Errorf("the peer holds %v, want fw in the scope fw", got)
	}
}

// peerForm posts a form to a peer's page through the hub, with the hub's form token.
func (e *env) peerForm(path string, values url.Values) reply {
	e.t.Helper()
	values.Set("csrf", e.portal.token(e.user))
	return e.do(http.MethodPost, path, strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": e.web.URL})
}

func TestAScopeWhoseProjectLeftItsHostOpensNoProfile(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	key := e.newScope(`{"name":"s","members":[{"host":"local","project":"app"}],"profiles":["web"]}`)
	if err := e.srv.RemoveProject(t.Context(), "app"); err != nil {
		t.Fatal(err)
	}

	checkIs(t, e.check(key, "/web/x"), http.StatusForbidden)
	contains(t, e.get("/scopes/s", http.StatusOK), "The check opens none of its profiles", "project local/app is not known to the hub")
}

func TestAScopesFileWithABadHashStopsTheStart(t *testing.T) {
	t.Parallel()
	for name, hash := range map[string]string{"not hex": "zz", "too short": "abcd"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := scopeEnvWith(t, testProfiles)
			e.newProject("app", "code")
			err := e.srv.State().Update(t.Context(), func(tx *state.Tx) error {
				return scopeDocs.Each(tx, "", func(name string, sc authz.Scope) error {
					sc.Hash = hash
					return scopeDocs.Put(tx, name, sc)
				})
			})
			if err != nil {
				t.Fatal(err)
			}

			_, err = New(t.Context(), e.srv, e.cfg, e.portal.store, Options{})

			if err == nil || !strings.Contains(err.Error(), "bad hash") {
				t.Errorf("start = %v, want a bad hash error", err)
			}
		})
	}
}

func TestAScopesPageShowsOnlyItsOwnRecentEntries(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	e.newScope(`{"name":"pair","members":[{"host":"local","project":"app"}]}`)
	e.newScope(`{"name":"duo","members":[{"host":"local","project":"app"}]}`)
	e.srv.Audit(gateway.AuditEntry{Actor: gateway.ScopePrefix + "pair", Action: "session.start", Project: "app"})
	e.srv.Audit(gateway.AuditEntry{Actor: gateway.ScopePrefix + "duo", Action: "session.end", Project: "app"})
	e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "project.update", Target: "pair"})

	page := e.get("/scopes/pair", http.StatusOK)

	contains(t, page, "scope.create pair", "scope:pair session.start")
	for _, other := range []string{"scope.create duo", "session.end", "project.update"} {
		if strings.Contains(page, other) {
			t.Errorf("the page of pair shows %q", other)
		}
	}
}

func TestAnOldScopesFileIsMovedIntoTheStore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sum, sum2 := sha256.Sum256([]byte(authz.KeyPrefix+"old")), sha256.Sum256([]byte(authz.KeyPrefix+"older"))
	body := `{"version":1,"scopes":[{"name":"old","members":[],"hash":"` + hex.EncodeToString(sum[:]) + `","created":"2026-01-01T00:00:00Z"},
		{"name":"older","members":[],"hash":"` + hex.EncodeToString(sum2[:]) + `","created":"2026-01-01T00:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(e.state, "scopes.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	r := e.restarted(testProfiles)

	for _, name := range []string{"old", "older"} {
		if _, err := r.portal.scopes.Get(name); err != nil {
			t.Errorf("the old scope %s = %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.state, "scopes.json.imported")); err != nil {
		t.Errorf("the old file is not set aside: %v", err)
	}
}

func TestABrokenScopesFileStopsThePortal(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"not JSON": "{", "a newer version": `{"version":2,"scopes":[]}`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			if err := os.WriteFile(filepath.Join(e.state, "scopes.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := New(t.Context(), e.srv, e.cfg, nil, Options{})

			if err == nil || !strings.Contains(err.Error(), "scopes") {
				t.Errorf("New = %v", err)
			}
		})
	}
}

// identitySecret is the token of the edge's identity check in the identity tests.
const identitySecret = "edge-identity-secret-0123456789"

// identityEnv is newEnv with the edge's identity check on.
func identityEnv(t *testing.T) *env {
	t.Helper()
	file := filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(file, []byte(identitySecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return newEnvWith(t, func(c *gateway.PortalListener) { c.Identity = &gateway.PortalIdentity{TokenFile: file, Scope: "sb"} })
}

// checkUser asks the edge's check about a user that the edge verified.
func (e *env) checkUser(secret, user, grant, path string) reply {
	e.t.Helper()
	saved := e.user
	e.user = ""
	defer func() { e.user = saved }()
	return e.do(http.MethodGet, authz.CheckPath, nil, map[string]string{
		authz.HeaderOriginalURI: path, authz.HeaderIdentity: secret, gateway.HeaderAgentUser: user, authz.HeaderGrant: grant,
	})
}

func TestTheOwnerGivesAScopeItsUsersAndTheCheckOpensItForThem(t *testing.T) {
	t.Parallel()
	e := identityEnv(t)
	key := e.newProject("app", "code").Scope.Key

	before := e.checkUser(identitySecret, "alice", "sb", "/lab/app/mcp")
	e.apiTo(http.StatusOK, http.MethodPatch, "/api/v1/scopes/app", `{"users":["alice"],"oauthOnly":true}`)
	after := e.checkUser(identitySecret, "alice", "sb", "/lab/app/mcp")
	spoofed := e.checkUser("wrong-secret-0123456789", "alice", "sb", "/lab/app/mcp")

	checkIs(t, before, http.StatusForbidden)
	checkIs(t, after, http.StatusOK)
	checkIs(t, spoofed, http.StatusUnauthorized)
	checkIs(t, e.check(key, "/lab/app/mcp"), http.StatusUnauthorized)
	if after.Header.Get(gateway.HeaderScope) != "app" || after.Header.Get(gateway.HeaderAgentUser) != "alice" {
		t.Errorf("check = %v", after.Header)
	}
	if audit := e.get("/api/v1/audit?action=scope.update", http.StatusOK); !strings.Contains(audit, "users alice; sign-in only") {
		t.Errorf("audit = %s", audit)
	}
}
