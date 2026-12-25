package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// idp is a fake identity provider. It answers the introspection of each token that it knows, and else as Kanidm
// does, with 401.
type idp struct {
	mu      sync.Mutex
	answers map[string]string
	status  int
	asked   int
}

func (p *idp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked++
	a, ok := p.answers[r.PostFormValue("token")]
	switch {
	case p.status != 0:
		w.WriteHeader(p.status)
	case !ok || r.Method != http.MethodPost:
		w.WriteHeader(http.StatusUnauthorized)
	default:
		_, _ = w.Write([]byte(a))
	}
}

// claims is a good answer for the token of a user, with the changes of more.
func claims(user, grant string, more map[string]any) string {
	c := map[string]any{"active": true, "iss": "https://idp.example/sb", "aud": "switchboard", "sub": user, "scope": grant}
	maps.Copy(c, more)
	b, _ := json.Marshal(c)
	return string(b)
}

// identityRig is a rig whose check asks the provider idp about a token.
type identityRig struct {
	*rig
	idp *idp
}

func newIdentityRig(t *testing.T, h fakeHosts) *identityRig {
	t.Helper()
	r := &identityRig{rig: newRig(t, h), idp: &idp{answers: map[string]string{}}}
	srv := httptest.NewServer(r.idp)
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r.cfg.Identity = &Identity{
		URL: srv.URL, Issuer: "https://idp.example/sb", Audience: "switchboard", Scope: "sb", Client: client, Log: slog.New(slog.DiscardHandler),
	}
	return r
}

// users gives a scope its users, and maybe refuses its key.
func (r *rig) users(t *testing.T, name string, oauthOnly bool, users ...string) {
	t.Helper()
	if _, err := r.Update(t.Context(), name, Edit{Users: &users, OAuthOnly: &oauthOnly}); err != nil {
		t.Fatal(err)
	}
}

// checkToken asks the edge's check for a token and a path.
func (r *rig) checkToken(token, path string, more ...[2]string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(r.t.Context(), http.MethodGet, CheckPath, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, h := range more {
		req.Header.Add(h[0], h[1])
	}
	req.Header.Set(HeaderOriginalURI, path)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// checkUser asks the edge's check with a good token of a user.
func (r *identityRig) checkUser(user, grant, path string) *httptest.ResponseRecorder {
	r.idp.mu.Lock()
	r.idp.answers["good"] = claims(user, grant, nil)
	r.idp.mu.Unlock()
	return r.checkToken("good", path)
}

func TestTheCheckOpensAScopeForItsUser(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	w := r.checkUser("alice", "openid sb", "/lab/app/mcp")

	if w.Code != http.StatusOK || w.Header().Get(gateway.HeaderScope) != "s" || w.Header().Get(gateway.HeaderAgentUser) != "alice" {
		t.Errorf("check = %d %v", w.Code, w.Header())
	}
	if sc, _ := r.Get("s"); !sc.LastUsed.Equal(r.stamp()) {
		t.Errorf("last used = %v", sc.LastUsed)
	}
}

func TestTheCheckRefusesAUserOutsideTheScope(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	for name, w := range map[string]*httptest.ResponseRecorder{
		"other user":   r.checkUser("bob", "sb", "/lab/app/mcp"),
		"other path":   r.checkUser("alice", "sb", "/lab/repo/mcp"),
		"two sb names": r.checkUser("alice", "sb sb:s sb:t", "/lab/app/mcp"),
		"named other":  r.checkUser("alice", "sb sb:t", "/lab/app/mcp"),
	} {
		if w.Code != http.StatusForbidden || w.Header().Get(gateway.HeaderScope) != "" {
			t.Errorf("%s = %d %v", name, w.Code, w.Header())
		}
	}
}

func TestTheCheckNeedsTheBaseScopeAndOneValidUser(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	for name, w := range map[string]*httptest.ResponseRecorder{
		"no base scope": r.checkUser("alice", "sb:s", "/lab/app/mcp"),
		"no grant":      r.checkUser("alice", "", "/lab/app/mcp"),
		"no user":       r.checkUser("", "sb", "/lab/app/mcp"),
		"bad user":      r.checkUser("al ice", "sb", "/lab/app/mcp"),
	} {
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != `Bearer scope="sb"` {
			t.Errorf("%s = %d %v", name, w.Code, w.Header())
		}
	}
}

func TestATokenThatIsNotForThisHubIsRefused(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]string{
		"not active":       claims("alice", "sb", map[string]any{"active": false}),
		"another issuer":   claims("alice", "sb", map[string]any{"iss": "https://idp.example/other"}),
		"another audience": claims("alice", "sb", map[string]any{"aud": "other"}),
		"other audiences":  claims("alice", "sb", map[string]any{"aud": []string{"other", "more"}}),
		"no audience":      claims("alice", "sb", map[string]any{"aud": nil}),
		"just expired":     claims("alice", "sb", map[string]any{"exp": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix()}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newIdentityRig(t, hosts())
			r.create(t, "s", []Member{app})
			r.users(t, "s", false, "alice")
			r.idp.answers["t"] = answer

			w := r.checkToken("t", "/lab/app/mcp")

			if w.Code != http.StatusUnauthorized || w.Header().Get(gateway.HeaderScope) != "" || w.Header().Get("WWW-Authenticate") != `Bearer scope="sb"` {
				t.Errorf("check = %d %v", w.Code, w.Header())
			}
		})
	}
}

func TestATokenThatStillLivesForOneOfItsAudiencesOpensAScope(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")
	r.idp.answers["t"] = claims("alice", "sb", map[string]any{"aud": []string{"other", "switchboard"}, "exp": r.now.Unix() + 1})

	w := r.checkToken("t", "/lab/app/mcp")

	if w.Code != http.StatusOK || w.Header().Get(gateway.HeaderAgentUser) != "alice" {
		t.Errorf("check = %d %v", w.Code, w.Header())
	}
}

func TestAProviderThatGivesNoAnswerIsNotARefusal(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*idp){
		"an error":      func(p *idp) { p.status = http.StatusInternalServerError },
		"a redirect":    func(p *idp) { p.status = http.StatusTemporaryRedirect },
		"not JSON":      func(p *idp) { p.answers["t"] = "<html>" },
		"a long answer": func(p *idp) { p.answers["t"] = claims("alice", "sb", nil) + strings.Repeat(" ", maxIntrospection) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newIdentityRig(t, hosts())
			r.create(t, "s", []Member{app})
			r.users(t, "s", false, "alice")
			set(r.idp)

			w := r.checkToken("t", "/lab/app/mcp")

			if w.Code != http.StatusServiceUnavailable || w.Header().Get(gateway.HeaderScope) != "" {
				t.Errorf("check = %d %v", w.Code, w.Header())
			}
		})
	}
}

func TestTheCheckAsksTheProviderOnlyAboutAToken(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	key := r.create(t, "s", []Member{app})

	good := r.checkToken(key, "/lab/app/mcp", [2]string{gateway.HeaderAgentUser, "mallory"})
	refused := map[string]*httptest.ResponseRecorder{
		"nothing":     r.checkToken("", "/lab/app/mcp"),
		"a bad key":   r.checkToken(KeyPrefix+"x", "/lab/app/mcp"),
		"a bad token": r.checkToken("a b", "/lab/app/mcp"),
		"a long one":  r.checkToken(strings.Repeat("a", maxToken+1), "/lab/app/mcp"),
		"two tokens":  r.checkToken("a", "/lab/app/mcp", [2]string{"Authorization", "Bearer b"}),
		"basic":       r.checkToken("", "/lab/app/mcp", [2]string{"Authorization", "Basic YTpi"}),
	}

	// The key opens the scope, and the answer names no user, so the edge blanks a client's own copy.
	if u, ok := good.Header()[gateway.HeaderAgentUser]; good.Code != http.StatusOK || !ok || u[0] != "" {
		t.Errorf("a key with a user header = %d %v", good.Code, good.Header())
	}
	for name, w := range refused {
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d", name, w.Code)
		}
	}
	if r.idp.asked != 0 {
		t.Errorf("the provider was asked %d times", r.idp.asked)
	}
}

func TestATokenWorksBesideAKeyHeaderOfItsOwn(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.cfg.KeyHeader = "X-Key"
	key := r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")
	r.idp.answers["t"] = claims("alice", "sb", nil)

	token := r.checkToken("t", "/lab/app/mcp")
	withKey := r.checkToken("t", "/lab/app/mcp", [2]string{"X-Key", key})

	if token.Code != http.StatusOK || token.Header().Get(gateway.HeaderAgentUser) != "alice" {
		t.Errorf("a token = %d %v", token.Code, token.Header())
	}
	if withKey.Code != http.StatusOK || withKey.Header().Get(gateway.HeaderAgentUser) != "" {
		t.Errorf("a key wins over a token: %d %v", withKey.Code, withKey.Header())
	}
}

func TestAFloodOfBadTokensStopsBeforeTheProvider(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")
	r.idp.answers["new"] = claims("alice", "sb", nil)
	r.idp.answers["old"] = claims("alice", "sb", nil)
	r.checkToken("old", "/lab/app/mcp")
	for range failBurst {
		if w := r.checkToken("bad", "/lab/app/mcp"); w.Code != http.StatusUnauthorized {
			t.Fatalf("a bad token within the limit = %d", w.Code)
		}
	}
	asked := r.idp.asked

	bad, unseen := r.checkToken("bad", "/lab/app/mcp"), r.checkToken("new", "/lab/app/mcp")
	if bad.Code != http.StatusTooManyRequests || unseen.Code != http.StatusTooManyRequests || r.idp.asked != asked {
		t.Errorf("past the limit: bad = %d, a token not seen before = %d, %d more questions", bad.Code, unseen.Code, r.idp.asked-asked)
	}
	if old := r.checkToken("old", "/lab/app/mcp"); old.Code != http.StatusOK || r.idp.asked != asked+1 {
		t.Errorf("a token that was good = %d, with %d questions, want 200 with 1", old.Code, r.idp.asked-asked)
	}
	r.now = r.now.Add(time.Second)
	if unseen := r.checkToken("new", "/lab/app/mcp"); unseen.Code != http.StatusOK {
		t.Errorf("a new token a second later = %d", unseen.Code)
	}
}

func TestGoodTokensDoNotUseTheLimitUp(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")

	for i := range failBurst + 10 {
		token := "t" + strconv.Itoa(i)
		r.idp.answers[token] = claims("alice", "sb", nil)
		if w := r.checkToken(token, "/lab/app/mcp"); w.Code != http.StatusOK {
			t.Fatalf("good token %d = %d", i, w.Code)
		}
	}
}

func TestATokenThatEndedIsRefusedAtOnceAndForgotten(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")
	r.idp.answers["t"] = claims("alice", "sb", nil)
	r.checkToken("t", "/lab/app/mcp")
	delete(r.idp.answers, "t")

	first := r.checkToken("t", "/lab/app/mcp")
	for range failBurst {
		r.checkToken("t", "/lab/app/mcp")
	}

	if first.Code != http.StatusUnauthorized {
		t.Errorf("an ended token = %d", first.Code)
	}
	// One question found it good. Each other one used the limit.
	if r.idp.asked != failBurst+1 {
		t.Errorf("%d questions, want %d", r.idp.asked, failBurst+1)
	}
}

func TestTheMemoryOfGoodTokensIsBounded(t *testing.T) {
	t.Parallel()
	var g goodTokens
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := range maxGood + 1 {
		g.add("t"+strconv.Itoa(i), now.Add(time.Duration(i)*time.Millisecond))
	}

	if len(g.until) != maxGood || g.has("t0", now) || !g.has("t1", now) || !g.has("t"+strconv.Itoa(maxGood), now) {
		t.Errorf("%d tokens, want %d without the oldest", len(g.until), maxGood)
	}
	if g.has("t1", now.Add(goodFor+time.Millisecond)) {
		t.Error("a token is remembered past its time")
	}
}

func TestTheCheckTakesNoTokenWithoutIdentityConfig(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{app})

	w := r.checkToken("t", "/lab/app/mcp")

	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("check = %d %v", w.Code, w.Header())
	}
}

func TestANamedScopeWinsAndOtherwiseTheFirstByName(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "b", []Member{app})
	r.create(t, "a", []Member{app})
	r.users(t, "a", false, "alice")
	r.users(t, "b", false, "alice")

	first := r.checkUser("alice", "sb", "/lab/app/mcp")
	named := r.checkUser("alice", "sb sb:b", "/lab/app/mcp")

	if first.Header().Get(gateway.HeaderScope) != "a" || named.Header().Get(gateway.HeaderScope) != "b" {
		t.Errorf("first = %v, named = %v", first.Header(), named.Header())
	}
}

func TestAnOAuthOnlyScopeRefusesItsKey(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	key := r.create(t, "s", []Member{app})
	r.users(t, "s", true, "alice")

	w := r.check(key, "/lab/app/mcp")

	if w.Code != http.StatusUnauthorized {
		t.Errorf("key of a sign-in only scope = %d", w.Code)
	}
	if user := r.checkUser("alice", "sb", "/lab/app/mcp"); user.Code != http.StatusOK {
		t.Errorf("user = %d", user.Code)
	}
}

func TestScopeUsersAreCheckedAndSorted(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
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
	r := newIdentityRig(t, hosts())
	browse, notes := Member{Host: "hub", Project: "browse"}, Member{Host: "hub", Project: "notes"}
	r.create(t, "b", []Member{browse})
	r.create(t, "n", []Member{notes})
	r.users(t, "b", false, "alice")
	r.users(t, "n", false, "alice")

	unnamed := r.checkUser("alice", "sb", "/lab/browse/mcp")
	// An empty name names no scope.
	empty := r.checkUser("alice", "sb sb:", "/lab/browse/mcp")
	namedWeb := r.checkUser("alice", "sb sb:b", "/lab/browse/mcp")
	namedData := r.checkUser("alice", "sb sb:n", "/lab/notes/mcp")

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
	r := newIdentityRig(t, h)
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

	app := r.checkUser("alice", "sb", "/lab/app/mcp")
	web := r.checkUser("alice", "sb", "/web/x")

	if app.Code != http.StatusOK || app.Header().Get(gateway.HeaderScope) != "a" || web.Code != http.StatusOK || web.Header().Get(gateway.HeaderScope) != "w" {
		t.Errorf("app = %d %v, web = %d %v", app.Code, app.Header(), web.Code, web.Header())
	}
}

func TestATokenHasTheCharactersOfRFC6750Only(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice")
	all := "azAZ09-._~+/="
	longest := all + strings.Repeat("a", maxToken-len(all))
	r.idp.answers[longest] = claims("alice", "sb", nil)

	if w := r.checkToken(longest, "/lab/app/mcp"); w.Code != http.StatusOK {
		t.Errorf("the longest token with every kind of character = %d", w.Code)
	}

	// These are the neighbours of the letters and digits, and some characters far from them.
	for _, c := range "`{@[:!\"%é" {
		bad := "a" + string(c)
		r.idp.answers[bad] = claims("alice", "sb", nil)
		if w := r.checkToken(bad, "/lab/app/mcp"); w.Code != http.StatusUnauthorized {
			t.Errorf("a token with %q = %d", c, w.Code)
		}
	}
}

func TestTheLogHasAFailureOfTheProviderButNotAnAgentThatLeft(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ left, logged bool }{
		"the provider failed": {left: false, logged: true},
		"the agent left":      {left: true, logged: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newIdentityRig(t, hosts())
			r.idp.status = http.StatusInternalServerError
			var log bytes.Buffer
			r.cfg.Identity.Log = slog.New(slog.NewTextHandler(&log, nil))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.left {
				cancel()
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, CheckPath, nil)
			req.Header.Set("Authorization", "Bearer the-token")
			req.Header.Set(HeaderOriginalURI, "/lab/app/mcp")

			r.ServeHTTP(httptest.NewRecorder(), req)

			if got := strings.Contains(log.String(), "gave no answer"); got != c.logged || strings.Contains(log.String(), "the-token") {
				t.Errorf("log = %q, want a line: %v, and never the token", log.String(), c.logged)
			}
		})
	}
}

func TestAFloodDuringAnOutageOfTheProviderDoesNotFillTheLog(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.idp.status = http.StatusInternalServerError
	var log bytes.Buffer
	r.cfg.Identity.Log = slog.New(slog.NewTextHandler(&log, nil))

	r.good.add("known", r.now)
	for range failBurst {
		if w := r.checkToken("t", "/lab/app/mcp"); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("check = %d", w.Code)
		}
	}
	past := r.checkToken("t", "/lab/app/mcp")
	known := r.checkToken("known", "/lab/app/mcp")

	if past.Code != http.StatusTooManyRequests || known.Code != http.StatusServiceUnavailable {
		t.Errorf("past the limit: an unknown token = %d, a known one = %d", past.Code, known.Code)
	}
	if n := strings.Count(log.String(), "gave no answer"); n != failBurst {
		t.Errorf("%d lines in the log, want %d", n, failBurst)
	}
}
