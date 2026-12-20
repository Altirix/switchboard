package authz

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

const identityToken = "edge-identity-secret-0123456789"

// newIdentityRig is a rig whose check takes a user from the edge with the token identityToken.
func newIdentityRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, hosts())
	r.cfg.Identity = &Identity{Token: []byte(identityToken), Scope: "sb"}
	return r
}

// users gives a scope its users, and maybe refuses its key.
func (r *rig) users(t *testing.T, name string, oauthOnly bool, users ...string) {
	t.Helper()
	if _, err := r.Update(t.Context(), name, Edit{Users: &users, OAuthOnly: &oauthOnly}); err != nil {
		t.Fatal(err)
	}
}

// checkUser asks the edge's check for a user with a grant and a path. A token of "" sends no identity header.
func (r *rig) checkUser(token, user, grant, path string, more ...[2]string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(r.t.Context(), http.MethodGet, CheckPath, nil)
	if token != "" {
		req.Header.Set(HeaderIdentity, token)
	}
	if user != "" {
		req.Header.Set(gateway.HeaderAgentUser, user)
	}
	if grant != "" {
		req.Header.Set(HeaderGrant, grant)
	}
	for _, h := range more {
		req.Header.Add(h[0], h[1])
	}
	req.Header.Set(HeaderOriginalURI, path)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestTheCheckOpensAScopeForItsUser(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	w := r.checkUser(identityToken, "alice", "openid sb", "/lab/app/mcp")

	if w.Code != http.StatusOK || w.Header().Get(gateway.HeaderScope) != "s" || w.Header().Get(gateway.HeaderAgentUser) != "alice" {
		t.Errorf("check = %d %v", w.Code, w.Header())
	}
	if sc, _ := r.Get("s"); !sc.LastUsed.Equal(r.stamp()) {
		t.Errorf("last used = %v", sc.LastUsed)
	}
}

func TestTheCheckRefusesAUserOutsideTheScope(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	for name, w := range map[string]*httptest.ResponseRecorder{
		"other user":   r.checkUser(identityToken, "bob", "sb", "/lab/app/mcp"),
		"other path":   r.checkUser(identityToken, "alice", "sb", "/lab/repo/mcp"),
		"two sb names": r.checkUser(identityToken, "alice", "sb sb:s sb:t", "/lab/app/mcp"),
		"named other":  r.checkUser(identityToken, "alice", "sb sb:t", "/lab/app/mcp"),
	} {
		if w.Code != http.StatusForbidden || w.Header().Get(gateway.HeaderScope) != "" {
			t.Errorf("%s = %d %v", name, w.Code, w.Header())
		}
	}
}

func TestTheCheckNeedsTheBaseScopeAndOneValidUser(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	for name, w := range map[string]*httptest.ResponseRecorder{
		"no base scope": r.checkUser(identityToken, "alice", "sb:s", "/lab/app/mcp"),
		"no grant":      r.checkUser(identityToken, "alice", "", "/lab/app/mcp"),
		"no user":       r.checkUser(identityToken, "", "sb", "/lab/app/mcp"),
		"bad user":      r.checkUser(identityToken, "al ice", "sb", "/lab/app/mcp"),
		"two users":     r.checkUser(identityToken, "alice", "sb", "/lab/app/mcp", [2]string{gateway.HeaderAgentUser, "bob"}),
	} {
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != `Bearer scope="sb"` {
			t.Errorf("%s = %d %v", name, w.Code, w.Header())
		}
	}
}

func TestAUserWithoutTheEdgesSecretIsNotRead(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	key := r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	wrong := r.checkUser("not-the-secret", "alice", "sb", "/lab/app/mcp")
	none := r.checkUser("", "alice", "sb", "/lab/app/mcp")
	withKey := r.checkUser("", "mallory", "sb", "/lab/app/mcp", [2]string{"Authorization", "Bearer " + key})

	if wrong.Code != http.StatusUnauthorized || none.Code != http.StatusUnauthorized {
		t.Errorf("without the secret = %d, %d", wrong.Code, none.Code)
	}
	// The key opens the scope, and the answer names no user, so the edge blanks a client's own copy.
	if u, ok := withKey.Header()[gateway.HeaderAgentUser]; withKey.Code != http.StatusOK || !ok || u[0] != "" {
		t.Errorf("a key with a user header = %d %v", withKey.Code, withKey.Header())
	}
}

func TestTheCheckIgnoresAUserWithoutIdentityConfig(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	w := r.checkUser(identityToken, "alice", "sb", "/lab/app/mcp")

	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("check = %d %v", w.Code, w.Header())
	}
}

func TestANamedScopeWinsAndOtherwiseTheFirstByName(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	r.create(t, "b", []Member{app})
	r.create(t, "a", []Member{app})
	r.users(t, "a", false, "alice")
	r.users(t, "b", false, "alice")

	first := r.checkUser(identityToken, "alice", "sb", "/lab/app/mcp")
	named := r.checkUser(identityToken, "alice", "sb sb:b", "/lab/app/mcp")

	if first.Header().Get(gateway.HeaderScope) != "a" || named.Header().Get(gateway.HeaderScope) != "b" {
		t.Errorf("first = %v, named = %v", first.Header(), named.Header())
	}
}

func TestAnOAuthOnlyScopeRefusesItsKey(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	key := r.create(t, "s", []Member{app})
	r.users(t, "s", true, "alice")

	w := r.check(key, "/lab/app/mcp")

	if w.Code != http.StatusUnauthorized {
		t.Errorf("key of a sign-in only scope = %d", w.Code)
	}
	if user := r.checkUser(identityToken, "alice", "sb", "/lab/app/mcp"); user.Code != http.StatusOK {
		t.Errorf("user = %d", user.Code)
	}
}

func TestScopeUsersAreCheckedAndSorted(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	r.create(t, "s", []Member{app})
	yes := true

	got, err := r.Update(t.Context(), "s", Edit{Users: &[]string{"bob", "alice", "bob"}})
	_, errBad := r.Update(t.Context(), "s", Edit{Users: &[]string{"a,b"}})
	_, errEmpty := r.Update(t.Context(), "s", Edit{Users: &[]string{}, OAuthOnly: &yes})

	if err != nil || len(got.Users) != 2 || got.Users[0] != "alice" {
		t.Errorf("users = %v %v", got.Users, err)
	}
	for _, e := range []error{errBad, errEmpty} {
		if !errors.Is(e, ErrUsers) || !errors.Is(e, ErrInvalid) || !strings.HasPrefix(e.Error(), "invalid scope: ") {
			t.Errorf("err = %v, want an invalid scope that names its users", e)
		}
	}
	_, errRule := r.Update(t.Context(), "s", Edit{Members: &[]Member{{Host: "hub", Project: "nope"}}})
	if !errors.Is(errRule, ErrInvalid) || errors.Is(errRule, ErrUsers) {
		t.Errorf("a refusal of the members = %v, want no users error", errRule)
	}
}

func TestATokenOfAUserWhoseScopesMixWebAndDataMustNameOne(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t)
	browse, notes := Member{Host: "hub", Project: "browse"}, Member{Host: "hub", Project: "notes"}
	r.create(t, "b", []Member{browse})
	r.create(t, "n", []Member{notes})
	r.users(t, "b", false, "alice")
	r.users(t, "n", false, "alice")

	unnamed := r.checkUser(identityToken, "alice", "sb", "/lab/browse/mcp")
	// An empty name names no scope.
	empty := r.checkUser(identityToken, "alice", "sb sb:", "/lab/browse/mcp")
	namedWeb := r.checkUser(identityToken, "alice", "sb sb:b", "/lab/browse/mcp")
	namedData := r.checkUser(identityToken, "alice", "sb sb:n", "/lab/notes/mcp")

	var body map[string]string
	_ = json.Unmarshal(unnamed.Body.Bytes(), &body)
	want := "the scopes of this user together mix web reading with data or git: ask for one scope with sb:<name>"
	if unnamed.Code != http.StatusForbidden || body["error"] != want || body["user"] != "alice" || unnamed.Header().Get(gateway.HeaderScope) != "" {
		t.Errorf("a token that names no scope = %d %q %v", unnamed.Code, unnamed.Body.String(), unnamed.Header())
	}
	if empty.Code != http.StatusForbidden {
		t.Errorf("a token with an empty scope name = %d", empty.Code)
	}
	if namedWeb.Header().Get(gateway.HeaderScope) != "b" || namedData.Header().Get(gateway.HeaderScope) != "n" {
		t.Errorf("named = %d %v, %d %v", namedWeb.Code, namedWeb.Header(), namedData.Code, namedData.Header())
	}
}

func TestScopesThatKeepTheRuleTogetherNeedNoName(t *testing.T) {
	t.Parallel()
	h := hosts()
	r := newRig(t, h)
	r.cfg.Identity = &Identity{Token: []byte(identityToken), Scope: "sb"}
	r.create(t, "a", []Member{app})
	r.create(t, "w", nil, "web")
	r.create(t, "o", []Member{{Host: "hub", Project: "repo"}})
	for _, name := range []string{"a", "w", "o"} {
		r.users(t, name, false, "alice")
	}
	// A scope of another user does not count either.
	r.create(t, "n", []Member{{Host: "hub", Project: "notes"}})
	r.users(t, "n", false, "bob")
	// The kind of repo now reads the web too, so scope o breaks the rule alone. It opens nothing, so it does not count.
	h["hub"].Projects["repo"] = Project{Kind: "git", Pushes: true, Web: true}

	app := r.checkUser(identityToken, "alice", "sb", "/lab/app/mcp")
	web := r.checkUser(identityToken, "alice", "sb", "/web/x")

	if app.Code != http.StatusOK || app.Header().Get(gateway.HeaderScope) != "a" || web.Code != http.StatusOK || web.Header().Get(gateway.HeaderScope) != "w" {
		t.Errorf("app = %d %v, web = %d %v", app.Code, app.Header(), web.Code, web.Header())
	}
}
