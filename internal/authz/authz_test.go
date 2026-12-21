package authz

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/state"
)

// fakeHosts is a hub with the host "hub" and its peers.
type fakeHosts map[string]Facts

func (h fakeHosts) Self() string { return "hub" }

func (h fakeHosts) Peers() []string {
	var out []string
	for name := range h {
		if name != "hub" {
			out = append(out, name)
		}
	}
	return out
}

func (h fakeHosts) Facts(host string) Facts { return h[host] }

// hosts is the hub with a code project, a project that pushes and one that holds data, and the peer "rea".
func hosts() fakeHosts {
	return fakeHosts{
		"hub": {Known: true, Prefix: "/lab", Projects: map[string]Project{
			"app": {Kind: "code"}, "repo": {Kind: "git", Pushes: true}, "notes": {Kind: "notes", Data: true},
			"browse": {Kind: "browser", Web: true}, "odd": {Kind: "odd", Web: true, Pushes: true},
		}},
		"rea": {Known: true, Prefix: "/rea", Projects: map[string]Project{"site": {Kind: "code"}}},
	}
}

var profiles = map[string]gateway.Profile{
	"web":  {Web: true, Paths: []string{"/web/*"}},
	"mail": {Data: true, Paths: []string{"/mail"}},
	"docs": {Paths: []string{"/docs/*/read"}},
}

// rig is an Authz on a new store, with a clock that the test moves.
type rig struct {
	*Authz
	t   *testing.T
	st  *state.Store
	dir string
	now time.Time
}

// openStore opens a store in a new folder, and gives both.
func openStore(t *testing.T) (*state.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dir
}

func newRig(t *testing.T, h fakeHosts) *rig {
	t.Helper()
	st, dir := openStore(t)
	r := &rig{t: t, st: st, dir: dir, now: time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)}
	var err error
	r.Authz, err = Open(t.Context(), st, dir, Config{Hosts: h, Profiles: profiles, Now: func() time.Time { return r.now }})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) create(t *testing.T, name string, members []Member, profiles ...string) string {
	t.Helper()
	key, err := r.Create(t.Context(), name, members, profiles)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// check asks the edge's check for a key and a path.
func (r *rig) check(key, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(r.t.Context(), http.MethodGet, CheckPath, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set(HeaderOriginalURI, path)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

var app = Member{Host: "hub", Project: "app"}

func TestANewKeyHasThePrefixAndOnlyItsHashIsKept(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())

	key := r.create(t, "s", []Member{app})

	sc, err := r.Get("s")
	sum := sha256.Sum256([]byte(key))
	if err != nil || !strings.HasPrefix(key, KeyPrefix) || len(key) != len(KeyPrefix)+43 || sc.Hash != hex.EncodeToString(sum[:]) {
		t.Errorf("key %q, scope %+v, %v", key, sc, err)
	}
	if !sc.Created.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) || !sc.Added[app.String()].Equal(r.now) {
		t.Errorf("created %v, added %v, want the second of the clock and the exact time", sc.Created, sc.Added)
	}
}

func TestTheCheckOpensTheProjectsPathOnly(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app})

	for path, want := range map[string]int{
		"/lab/app/mcp": http.StatusOK, "/lab/app/x?y=1": http.StatusOK, "/lab/apps/mcp": http.StatusForbidden,
		"/lab/repo/mcp": http.StatusForbidden, "/lab/app/../repo/mcp": http.StatusForbidden, "/web/x": http.StatusForbidden,
	} {
		w := r.check(key, path)
		if w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
		if scope := w.Header().Get(gateway.HeaderScope); (want == http.StatusOK) != (scope == "s") {
			t.Errorf("%s gives the scope header %q", path, scope)
		}
	}
}

func TestTheCheckFindsTheKeyInTheConfiguredHeader(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.cfg.KeyHeader = "X-Key"
	key := r.create(t, "s", []Member{app})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, CheckPath, nil)
	req.Header.Set("X-Key", key)
	req.Header.Set(HeaderOriginalURI, "/lab/app/mcp")
	w := httptest.NewRecorder()

	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK || r.KeyHeader() != "X-Key" {
		t.Errorf("check = %d", w.Code)
	}
}

func TestTheDefaultKeyHeaderIsAuthorization(t *testing.T) {
	t.Parallel()
	if h := newRig(t, hosts()).KeyHeader(); h != "Authorization" {
		t.Errorf("key header = %q", h)
	}
}

func TestTheCheckRefusesNoKeyOrABadKey(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app})

	for _, bad := range []string{"", "nope", KeyPrefix + "nope", key[:len(key)-1]} {
		if w := r.check(bad, "/lab/app/mcp"); w.Code != http.StatusUnauthorized {
			t.Errorf("key %q = %d", bad, w.Code)
		}
	}
}

func TestManyFailedChecksAreLimitedButAGoodKeyIsNot(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app})
	for range failBurst {
		if w := r.check("", "/lab/app/mcp"); w.Code != http.StatusUnauthorized {
			t.Fatalf("a check in the burst = %d", w.Code)
		}
	}

	limited := r.check("", "/lab/app/mcp")
	good := r.check(key, "/lab/app/mcp")
	r.now = r.now.Add(time.Second / failRate)
	again := r.check("", "/lab/app/mcp")
	limitedAgain := r.check("", "/lab/app/mcp")

	if limited.Code != http.StatusTooManyRequests || good.Code != http.StatusOK || again.Code != http.StatusUnauthorized ||
		limitedAgain.Code != http.StatusTooManyRequests {
		t.Errorf("limited %d, good %d, again %d, limited again %d", limited.Code, good.Code, again.Code, limitedAgain.Code)
	}
}

func TestTheFailLimiterFillsUpToItsBurstOnly(t *testing.T) {
	t.Parallel()
	var l failLimiter
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l.allow(now)
	now = now.Add(time.Hour)
	n := 0
	for l.allow(now) {
		n++
	}
	if n != failBurst {
		t.Errorf("allowed %d after an hour, want %d", n, failBurst)
	}
}

func TestCleanPath(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"/lab/app/mcp": "/lab/app/mcp", "/lab/app/mcp?a=b": "/lab/app/mcp", "/lab/a%20b": "/lab/a b",
		"/lab//app": "", "/lab/./app": "", "/lab/../app": "", "/lab/%2e%2e/app": "", `/lab\app`: "", "/lab/%00": "", "/lab/%zz": "",
		"/lab/..app/x": "/lab/..app/x", "/docs/secret#/read": "", "/lab/a%23b": "/lab/a#b", "/lab/app?a#b": "/lab/app",
	} {
		if got := cleanPath(raw); got != want {
			t.Errorf("cleanPath(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestProfilePattern(t *testing.T) {
	t.Parallel()
	re := profilePattern("/docs/*/read.x")
	for path, want := range map[string]bool{
		"/docs/a/read.x": true, "/docs/a/b/read.x": true, "/docs/a/readyx": false, "/x/docs/a/read.x": false,
	} {
		if re.MatchString(path) != want {
			t.Errorf("%s matches = %v", path, !want)
		}
	}
}

func TestPresentedKey(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]string{
		"sbk_a": "sbk_a", " Bearer  sbk_a ": "sbk_a", "bearer sbk_a": "sbk_a", "Basic sbk_a": "Basic sbk_a",
	} {
		if got := presentedKey(v); got != want {
			t.Errorf("presentedKey(%q) = %q", v, got)
		}
	}
}

func TestAGrantedProfileOpensItsPaths(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app}, "web", "docs")

	for path, want := range map[string]int{
		"/web/a": http.StatusOK, "/docs/x/read": http.StatusOK, "/docs/x/write": http.StatusForbidden, "/mail": http.StatusForbidden,
	} {
		if w := r.check(key, path); w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
}

func TestAPeerCannotClaimThePathsOfTheHubOrOfAProfile(t *testing.T) {
	t.Parallel()
	h := hosts()
	h["rea"] = Facts{Known: true, Prefix: "/lab", Projects: map[string]Project{"app": {}, "own": {}}}
	h["web"] = Facts{Known: true, Prefix: "", Projects: map[string]Project{"web": {}}}
	r := newRig(t, h)
	key := r.create(t, "s", []Member{{Host: "rea", Project: "app"}, {Host: "rea", Project: "own"}})
	hubKey := r.create(t, "h", []Member{app})
	webKey := r.create(t, "w", []Member{{Host: "web", Project: "web"}})

	if w := r.check(key, "/lab/app/mcp"); w.Code != http.StatusForbidden {
		t.Errorf("a peer's claim of the hub's path = %d", w.Code)
	}
	if w := r.check(key, "/lab/own/mcp"); w.Code != http.StatusOK {
		t.Errorf("the peer's own path = %d", w.Code)
	}
	if w := r.check(hubKey, "/lab/app/mcp"); w.Code != http.StatusOK {
		t.Errorf("the hub's own path = %d", w.Code)
	}
	if w := r.check(webKey, "/web/mcp"); w.Code != http.StatusForbidden {
		t.Errorf("a peer's claim of a profile's path = %d", w.Code)
	}
}

func TestAHostThatHasNotAnsweredOpensNothing(t *testing.T) {
	t.Parallel()
	h := hosts()
	r := newRig(t, h)
	key := r.create(t, "s", []Member{{Host: "rea", Project: "site"}})
	h["rea"] = Facts{Prefix: "/rea", Projects: map[string]Project{"site": {}}}

	if w := r.check(key, "/rea/site/mcp"); w.Code != http.StatusForbidden {
		t.Errorf("check = %d", w.Code)
	}
}

func TestTheRule(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	repo, notes := Member{Host: "hub", Project: "repo"}, Member{Host: "hub", Project: "notes"}
	browse := Member{Host: "hub", Project: "browse"}
	gone := Member{Host: "nowhere", Project: "x"}
	r.cfg.Hosts.(fakeHosts)["far"] = Facts{Known: true, Projects: map[string]Project{
		"a": {Kind: "tool", Undeclared: true}, "b": {Kind: "tool", Undeclared: true}, "c": {Kind: "other", Undeclared: true},
	}}
	farA, farB, farC := Member{Host: "far", Project: "a"}, Member{Host: "far", Project: "b"}, Member{Host: "far", Project: "c"}
	for name, c := range map[string]struct {
		members  []Member
		profiles []string
		want     string
	}{
		"web alone":            {nil, []string{"web"}, ""},
		"web and a project":    {[]Member{app}, []string{"web"}, ""},
		"data without web":     {[]Member{notes, repo}, []string{"mail"}, ""},
		"web and git":          {[]Member{repo}, []string{"web"}, "a scope cannot mix web reading (profile web) with your data or git: project hub/repo pushes to git"},
		"web and data":         {[]Member{notes}, []string{"web"}, "project hub/notes holds your data"},
		"web and mail":         {nil, []string{"mail", "web"}, "profile mail reaches your data"},
		"web kind alone":       {[]Member{browse, app}, []string{"docs"}, ""},
		"web kind and git":     {[]Member{browse, repo}, nil, "a scope cannot mix web reading (project hub/browse) with your data or git: project hub/repo pushes to git"},
		"web kind and mail":    {[]Member{browse}, []string{"mail"}, "profile mail reaches your data"},
		"web kind that pushes": {[]Member{{Host: "hub", Project: "odd"}}, nil, "project hub/odd also holds your data or pushes to git"},
		"one undeclared kind":  {[]Member{farA, farB, app}, []string{"docs"}, ""},
		"undeclared and web":   {[]Member{farA}, []string{"web"}, "does not say whether project far/a reads the web or holds your data, so a scope cannot mix it with others: set portal.peers.far.kinds.tool"},
		"undeclared and data":  {[]Member{farA, notes}, nil, "set portal.peers.far.kinds.tool"},
		"undeclared and git":   {[]Member{farA, repo}, nil, "set portal.peers.far.kinds.tool"},
		"two undeclared kinds": {[]Member{farA, farC}, nil, "set portal.peers.far.kinds.other, portal.peers.far.kinds.tool"},
		"web and the unknown":  {[]Member{gone, {Host: "hub", Project: "x"}}, []string{"web"}, "project nowhere/x is not known to the hub, project hub/x is not known to the hub"},
	} {
		got := r.Problem(c.members, c.profiles)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: problem %q, want %q", name, got, c.want)
		}
	}
}

func TestAScopeIsCheckedWhenMade(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	for name, c := range map[string]struct {
		members  []Member
		profiles []string
		want     string
	}{
		"empty":          {nil, nil, "at least one project or profile"},
		"unknown host":   {[]Member{{Host: "x", Project: "app"}}, nil, `host "x" is not known`},
		"unknown member": {[]Member{{Host: "hub", Project: "x"}}, nil, `host hub has no project "x"`},
		"unknown":        {nil, []string{"x"}, `profile "x" is not in the config`},
		"rule":           {[]Member{{Host: "hub", Project: "repo"}}, []string{"web"}, "cannot mix"},
	} {
		_, err := r.Create(t.Context(), "s", c.members, c.profiles)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if _, err := r.Create(t.Context(), "Bad Name", []Member{app}, nil); !errors.Is(err, ErrName) {
		t.Errorf("a bad name = %v", err)
	}
	if all := r.All(); len(all) != 0 {
		t.Errorf("refused scopes were kept: %+v", all)
	}
}

func TestAScopeKeepsItsMembersSortedAndOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	site := Member{Host: "rea", Project: "site"}

	r.create(t, "s", []Member{site, app, site}, "web", "docs", "web")

	sc, _ := r.Get("s")
	if !slices.Equal(sc.Members, []Member{app, site}) || !slices.Equal(sc.Profiles, []string{"docs", "web"}) {
		t.Errorf("scope %+v", sc)
	}
}

func TestANameIsTakenOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{app})

	_, err := r.Create(t.Context(), "s", nil, []string{"web"})
	_, errOwn := r.CreateOwn(t.Context(), "s", app)

	if !errors.Is(err, ErrExists) || !errors.Is(errOwn, ErrExists) {
		t.Errorf("a second s = %v, %v", err, errOwn)
	}
	if sc, _ := r.Get("s"); len(sc.Profiles) != 0 {
		t.Errorf("the first s changed: %+v", sc)
	}
}

func TestAnOwnScopeTakesAProjectTheHubHasNotReadYet(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	m := Member{Host: "rea", Project: "new"}

	_, err := r.CreateOwn(t.Context(), "new", m)
	_, errName := r.CreateOwn(t.Context(), "-", m)

	sc, gerr := r.Get("new")
	if err != nil || gerr != nil || sc.Own == nil || *sc.Own != m || !r.Info(sc).Own {
		t.Errorf("own scope %+v, %v, %v", sc, err, gerr)
	}
	if !errors.Is(errName, ErrName) {
		t.Errorf("a bad name = %v", errName)
	}
}

func TestAnUpdateChangesOnlyWhatItNames(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{app}, "docs")
	site := Member{Host: "rea", Project: "site"}
	r.now = r.now.Add(time.Hour)

	got, err := r.Update(t.Context(), "s", Edit{Members: &[]Member{site, app}})
	members, profiles := got.Members, got.Profiles

	sc, _ := r.Get("s")
	if err != nil || !slices.Equal(members, []Member{app, site}) || !slices.Equal(profiles, []string{"docs"}) || !slices.Equal(sc.Members, members) ||
		!slices.Equal(sc.Profiles, profiles) {
		t.Errorf("update = %v %v %v, scope %+v", members, profiles, err, sc)
	}
	if !sc.Added[site.String()].Equal(r.now) || sc.Added[app.String()].Equal(r.now) {
		t.Errorf("added = %v", sc.Added)
	}
	_, err = r.Update(t.Context(), "s", Edit{Profiles: &[]string{}})
	if sc, _ = r.Get("s"); err != nil || len(sc.Profiles) != 0 || len(sc.Members) != 2 {
		t.Errorf("an update of the profiles = %v, scope %+v", err, sc)
	}
}

func TestAnUpdateKeepsTheRule(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{{Host: "hub", Project: "repo"}})

	got, err := r.Update(t.Context(), "s", Edit{Profiles: &[]string{"web"}})
	members, profiles := got.Members, got.Profiles
	_, errNone := r.Update(t.Context(), "x", Edit{})

	if !errors.Is(err, ErrInvalid) || members != nil || profiles != nil || !errors.Is(errNone, ErrNoScope) {
		t.Errorf("update = %v %v %v, of no scope %v", members, profiles, err, errNone)
	}
}

// onceHosts runs then in the first read of a host's facts.
type onceHosts struct {
	fakeHosts
	then func()
}

func (h *onceHosts) Facts(host string) Facts {
	if then := h.then; then != nil {
		h.then = nil
		then()
	}
	return h.fakeHosts.Facts(host)
}

func TestAChangeDuringAnUpdateIsNotLost(t *testing.T) {
	t.Parallel()
	r := newIdentityRig(t, hosts())
	r.create(t, "s", []Member{app})
	r.users(t, "s", false, "alice", "mallory")
	var wg sync.WaitGroup
	revoke := func() {
		if _, err := r.Update(t.Context(), "s", Edit{Users: &[]string{"alice"}}); err != nil {
			t.Error(err)
		}
	}
	// The second change comes while the first is checked. It runs at once when it can, and else after the first.
	r.cfg.Hosts = &onceHosts{hosts(), func() {
		if r.book.mu.TryLock() {
			r.book.mu.Unlock()
			revoke()
			return
		}
		wg.Go(revoke)
	}}

	_, err := r.Update(t.Context(), "s", Edit{Profiles: &[]string{"docs"}})
	wg.Wait()

	if sc, _ := r.Get("s"); err != nil || !slices.Equal(sc.Users, []string{"alice"}) || !slices.Equal(sc.Profiles, []string{"docs"}) {
		t.Errorf("scope = %+v, %v, want the user removed and the profile added", sc, err)
	}
}

func TestAnUpdateGivesAnOldScopeItsAddedTimes(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{app})
	if err := r.book.change(t.Context(), func(scopes map[string]*Scope) error {
		scopes["s"].Added = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	_, err := r.Update(t.Context(), "s", Edit{Members: &[]Member{app, {Host: "rea", Project: "site"}}})

	if sc, _ := r.Get("s"); err != nil || len(sc.Added) != 1 {
		t.Errorf("added = %v, %v", sc.Added, err)
	}
}

func TestANewKeyStopsTheOldOne(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	old := r.create(t, "s", []Member{app})
	r.check(old, "/lab/app/mcp")
	r.now = r.now.Add(time.Hour)

	key, err := r.Rotate(t.Context(), "s")

	sc, _ := r.Get("s")
	if err != nil || r.check(old, "/lab/app/mcp").Code != http.StatusUnauthorized || !sc.Created.Equal(r.stamp()) {
		t.Errorf("rotate = %v, scope %+v", err, sc)
	}
	if r.check(key, "/lab/app/mcp").Code != http.StatusOK {
		t.Errorf("the new key does not open the path")
	}
	if _, err := r.Rotate(t.Context(), "x"); !errors.Is(err, ErrNoScope) {
		t.Errorf("rotate of no scope = %v", err)
	}
}

func TestARotatedScopeHasNotBeenUsed(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	old := r.create(t, "s", []Member{app})
	r.check(old, "/lab/app/mcp")

	if _, err := r.Rotate(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}

	if sc, _ := r.Get("s"); !sc.LastUsed.IsZero() {
		t.Errorf("last used = %v", sc.LastUsed)
	}
}

func TestARemovedScopesKeyStops(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app})

	err := r.Remove(t.Context(), "s")

	if _, gerr := r.Get("s"); err != nil || !errors.Is(gerr, ErrNoScope) || r.check(key, "/lab/app/mcp").Code != http.StatusUnauthorized {
		t.Errorf("remove = %v, get = %v", err, gerr)
	}
	if err := r.Remove(t.Context(), "s"); !errors.Is(err, ErrNoScope) {
		t.Errorf("a second remove = %v", err)
	}
}

func TestADroppedProjectLeavesItsScopes(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	site := Member{Host: "rea", Project: "site"}
	if _, err := r.CreateOwn(t.Context(), "app", app); err != nil {
		t.Fatal(err)
	}
	r.create(t, "pair", []Member{app, site})
	r.create(t, "both", []Member{app}, "docs")
	r.create(t, "other", []Member{site})
	since := r.now
	r.now = r.now.Add(time.Hour)
	r.create(t, "later", []Member{app})

	changed, removed, err := r.DropProject(t.Context(), app, since)

	if err != nil || !slices.Equal(changed, []string{"both", "pair"}) || !slices.Equal(removed, []string{"app"}) {
		t.Errorf("drop = %v %v %v", changed, removed, err)
	}
	if sc, _ := r.Get("pair"); !slices.Equal(sc.Members, []Member{site}) || len(sc.Added) != 1 {
		t.Errorf("pair = %+v", sc)
	}
	if sc, _ := r.Get("later"); len(sc.Members) != 1 {
		t.Errorf("a member added after the read left: %+v", sc)
	}
}

func TestAProjectMadeInTheSecondOfAReadStays(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	asked := r.now
	r.now = r.now.Add(time.Millisecond)
	site := Member{Host: "rea", Project: "site"}
	if _, err := r.CreateOwn(t.Context(), "site", site); err != nil {
		t.Fatal(err)
	}
	r.create(t, "s", []Member{app})
	if _, err := r.Update(t.Context(), "s", Edit{Members: &[]Member{app, site}}); err != nil {
		t.Fatal(err)
	}

	changed, removed, err := r.DropProject(t.Context(), site, asked)

	if err != nil || len(changed)+len(removed) != 0 {
		t.Errorf("drop = %v %v %v, want nothing: the project is newer than the read", changed, removed, err)
	}
}

func TestAnOwnScopeWithAnotherMemberStays(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	site := Member{Host: "rea", Project: "site"}
	if _, err := r.CreateOwn(t.Context(), "app", app); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Update(t.Context(), "app", Edit{Members: &[]Member{app, site}}); err != nil {
		t.Fatal(err)
	}

	_, removed, err := r.DropProject(t.Context(), app, r.now)

	if sc, gerr := r.Get("app"); err != nil || gerr != nil || len(removed) != 0 || !slices.Equal(sc.Members, []Member{site}) {
		t.Errorf("own scope %+v, %v, %v", sc, removed, err)
	}
}

func TestHeldNamesTheScopesOfEachProjectOfAHost(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	site := Member{Host: "rea", Project: "site"}
	r.create(t, "a", []Member{app, site})
	r.create(t, "b", []Member{app})

	held := r.Held("hub")

	if len(held) != 1 || !slices.Equal(held["app"], []string{"a", "b"}) {
		t.Errorf("held = %v", held)
	}
}

func TestGrantAndInfo(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	repo := Member{Host: "hub", Project: "repo"}
	for name, c := range map[string]struct {
		sc      Scope
		granted []string
		problem string
	}{
		"all":     {Scope{Members: []Member{app}, Profiles: []string{"docs", "web"}}, []string{"docs", "web"}, ""},
		"gone":    {Scope{Profiles: []string{"docs", "old", "older"}}, []string{"docs"}, "Not in the config, so not opened: profile old, older."},
		"rule":    {Scope{Members: []Member{repo}, Profiles: []string{"docs", "web"}}, []string{}, "The check opens none of its profiles: a scope cannot mix"},
		"nothing": {Scope{Members: []Member{app}}, []string{}, ""},
	} {
		info := r.Info(c.sc)
		if !slices.Equal(info.Granted, c.granted) || info.Granted == nil || !strings.HasPrefix(info.Problem, c.problem) ||
			(c.problem == "") != (info.Problem == "") {
			t.Errorf("%s: granted %q, problem %q", name, info.Granted, info.Problem)
		}
		if info.Members == nil || info.Profiles == nil {
			t.Errorf("%s: info has a nil list: %+v", name, info)
		}
	}
}

func TestAScopeOfAGoneProfileOpensOnlyWhatIsLeft(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", nil, "web")
	r.cfg.Profiles = map[string]gateway.Profile{"docs": profiles["docs"]}

	if w := r.check(key, "/web/a"); w.Code != http.StatusForbidden {
		t.Errorf("the path of a gone profile = %d", w.Code)
	}
}

func TestACheckMarksTheScopeUsedAndAFlushWritesIt(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app})

	r.check(key, "/lab/app/mcp")
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	stored, _, err := docs.Read(t.Context(), r.st, "s")
	if err != nil || !stored.LastUsed.Equal(r.stamp()) {
		t.Errorf("stored last use %v, %v", stored.LastUsed, err)
	}
	if sc, _ := r.Get("s"); !sc.LastUsed.Equal(r.stamp()) {
		t.Errorf("last use %v", sc.LastUsed)
	}
}

func TestAFlushWithNoNewUseDoesNotWrite(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{app})
	if err := r.st.Close(); err != nil {
		t.Fatal(err)
	}

	if err := r.Flush(t.Context()); err != nil {
		t.Errorf("flush wrote to the store: %v", err)
	}
	r.check("", "/x")
	if err := r.Flush(t.Context()); err != nil {
		t.Errorf("a failed check made the flush write: %v", err)
	}
}

func TestAFailedWriteChangesNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app})
	if err := r.st.Close(); err != nil {
		t.Fatal(err)
	}

	err := r.Remove(t.Context(), "s")

	if _, gerr := r.Get("s"); err == nil || gerr != nil || r.check(key, "/lab/app/mcp").Code != http.StatusOK {
		t.Errorf("remove = %v, get = %v", err, gerr)
	}
	if err := r.Flush(t.Context()); err == nil {
		t.Errorf("a flush of a used key on a closed store = nil")
	}
}

func TestACopyDoesNotChangeTheScope(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	r.create(t, "s", []Member{app}, "docs")

	for _, sc := range []Scope{r.All()[0], must(r.Get("s"))} {
		sc.Members[0].Project, sc.Profiles[0] = "x", "x"
		sc.Added["x"] = time.Time{}
	}

	if sc, _ := r.Get("s"); sc.Members[0] != app || sc.Profiles[0] != "docs" || len(sc.Added) != 1 {
		t.Errorf("scope %+v", sc)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestAllIsSortedByName(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	for _, name := range []string{"c", "a", "b"} {
		r.create(t, name, []Member{app})
	}

	var got []string
	for _, sc := range r.All() {
		got = append(got, sc.Name)
	}
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("all = %v", got)
	}
}

func TestTheScopesComeBackAfterARestart(t *testing.T) {
	t.Parallel()
	r := newRig(t, hosts())
	key := r.create(t, "s", []Member{app})

	again, err := Open(t.Context(), r.st, r.dir, r.cfg)
	if err != nil {
		t.Fatal(err)
	}

	r.Authz = again
	if w := r.check(key, "/lab/app/mcp"); w.Code != http.StatusOK {
		t.Errorf("check after a restart = %d", w.Code)
	}
}

func TestAnOldScopesFileIsMovedIn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sum := sha256.Sum256([]byte(KeyPrefix + "old"))
	body := `{"version":1,"scopes":[{"name":"old","members":[{"host":"hub","project":"app"}],"hash":"` + hex.EncodeToString(sum[:]) + `","created":"2026-01-01T00:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, "scopes.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := openStore(t)

	a, err := Open(t.Context(), st, dir, Config{Hosts: hosts(), Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}

	if sc, err := a.Get("old"); err != nil || sc.Members[0] != app {
		t.Errorf("old scope %+v, %v", sc, err)
	}
}

func TestABrokenStoreStopsTheOpen(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ file, hash, want string }{
		"not JSON":        {file: "{", want: "scopes"},
		"a newer version": {file: `{"version":2,"scopes":[]}`, want: "version 2"},
		"not hex":         {hash: "zz", want: "bad hash"},
		"too short":       {hash: "abcd", want: "bad hash"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, dir := openStore(t)
			if c.file != "" {
				if err := os.WriteFile(filepath.Join(dir, "scopes.json"), []byte(c.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.hash != "" {
				if err := st.Update(t.Context(), func(tx *state.Tx) error { return docs.Put(tx, "s", Scope{Name: "s", Hash: c.hash}) }); err != nil {
					t.Fatal(err)
				}
			}

			_, err := Open(t.Context(), st, dir, Config{Hosts: hosts(), Now: time.Now})

			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("open = %v, want %q", err, c.want)
			}
		})
	}
}

func TestAClosedStoreStopsTheOpen(t *testing.T) {
	t.Parallel()
	st, dir := openStore(t)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(t.Context(), st, dir, Config{Hosts: hosts(), Now: time.Now}); err == nil {
		t.Error("open of a closed store = nil")
	}
}

func TestMemberString(t *testing.T) {
	t.Parallel()
	if s := app.String(); s != "hub/app" {
		t.Errorf("member = %q", s)
	}
}

func TestAScopeWhoseKindBecameWebOpensNothing(t *testing.T) {
	t.Parallel()
	h := hosts()
	r := newRig(t, h)
	browse, repo := Member{Host: "hub", Project: "app"}, Member{Host: "hub", Project: "repo"}
	key := r.create(t, "s", []Member{browse, repo})
	h["hub"].Projects["app"] = Project{Kind: "code", Web: true}

	sc, _ := r.Get("s")
	info := r.Info(sc)

	for _, path := range []string{"/lab/app/mcp", "/lab/repo/mcp"} {
		if w := r.check(key, path); w.Code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", path, w.Code)
		}
	}
	if !strings.Contains(info.Problem, "opens nothing") {
		t.Errorf("problem = %q", info.Problem)
	}
}
