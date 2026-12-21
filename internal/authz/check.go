package authz

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the edge's check of a scope key or a user (docs/gateway.md, section 10.4). For each agent request,
// the edge asks the hub whether the key, or the user that the edge verified, opens the request's path. The answer is
// 200 with the scope and the user, 401 for no key or a bad key, and 403 for a path that no scope of the caller opens.
// It starts no session and writes no file.

const (
	// CheckPath is the path of the check on the hub's portal listener. No host name can start with "_".
	CheckPath = "/_scope/check"
	// HeaderOriginalURI is the path of the agent's request, as the edge sends it. The docs write it X-Original-URI.
	HeaderOriginalURI = "X-Original-Uri"
	// HeaderIdentity carries the secret of the edge's token check. Only with it does the check read HeaderGrant
	// and gateway.HeaderAgentUser.
	HeaderIdentity = "X-Switchboard-Identity"
	// HeaderGrant is the space-separated scopes of the caller's OAuth token, as the edge verified them.
	HeaderGrant = "X-Switchboard-Grant"
)

// failLimiter is a token bucket of failed checks: failRate each second, up to failBurst at once. Past it, a failed
// check answers 429. A good key is never limited.
type failLimiter struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
}

const (
	failRate  = 20
	failBurst = 200
)

// allow takes one token, and reports whether there was one.
func (l *failLimiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last.IsZero() {
		l.tokens = failBurst
	} else {
		l.tokens = min(failBurst, l.tokens+now.Sub(l.last).Seconds()*failRate)
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// cleanPath gives the path of the edge's original URI without its query, or "" when it is not a clean path. The
// check refuses a path with a dot segment, an empty segment, a backslash or a NUL: a server behind the edge may
// read it as another path.
func cleanPath(raw string) string {
	raw, _, _ = strings.Cut(raw, "?")
	path, err := url.PathUnescape(raw)
	if err != nil || strings.Contains(path, "//") || strings.ContainsAny(path, "\\\x00") {
		return ""
	}
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "." || seg == ".." {
			return ""
		}
	}
	return path
}

// opens reports whether a scope opens a path: an MCP path of one of its projects, or a path of a profile that the
// check grants.
func (a *Authz) opens(sc Scope, path string) bool {
	if a.Problem(sc.Members, nil) != "" {
		// A kind that became web breaks the rule with the projects alone. The check then opens nothing.
		return false
	}
	self := a.cfg.Hosts.Self()
	for _, m := range sc.Members {
		f := a.cfg.Hosts.Facts(m.Host)
		base := f.Prefix + "/" + m.Project + "/"
		if f.Known && strings.HasPrefix(path, base) && (m.Host == self || !a.contested(m.Host, base)) {
			return true
		}
	}
	granted, _ := a.Grant(sc)
	for _, name := range granted {
		for _, re := range a.paths[name] {
			if re.MatchString(path) {
				return true
			}
		}
	}
	return false
}

// contested reports whether a peer's project path reaches the path of another host's project, or of a profile. A
// peer reports its own prefix and project names, so a peer could claim the paths of another server at the edge. The
// hub then opens neither for the peer: its own config and the other hosts win.
func (a *Authz) contested(host, base string) bool {
	nests := func(x, y string) bool { return strings.HasPrefix(x, y) || strings.HasPrefix(y, x) }
	for _, other := range append([]string{a.cfg.Hosts.Self()}, a.cfg.Hosts.Peers()...) {
		if other == host {
			continue
		}
		f := a.cfg.Hosts.Facts(other)
		for name := range f.Projects {
			if nests(base, f.Prefix+"/"+name+"/") {
				return true
			}
		}
	}
	for _, pr := range a.cfg.Profiles {
		for _, pattern := range pr.Paths {
			if literal, _, _ := strings.Cut(pattern, "*"); literal != "" && nests(base, literal) {
				return true
			}
		}
	}
	return false
}

// profilePattern makes the regexp of a profile's path: it matches from the start of a path, and * matches any
// characters, / too.
func profilePattern(pattern string) *regexp.Regexp {
	parts := strings.Split(pattern, "*")
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}
	return regexp.MustCompile("^" + strings.Join(parts, ".*"))
}

// compileProfiles makes the regexps of each profile's paths.
func compileProfiles(profiles map[string]gateway.Profile) map[string][]*regexp.Regexp {
	out := make(map[string][]*regexp.Regexp, len(profiles))
	for name, pr := range profiles {
		for _, path := range pr.Paths {
			out[name] = append(out[name], profilePattern(path))
		}
	}
	return out
}

// ServeHTTP answers the edge's check. The caller lets only the edge reach it. It needs no signed-in user.
func (a *Authz) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := a.cfg.Now()
	path := cleanPath(r.Header.Get(HeaderOriginalURI))
	if a.fromIdentity(r) {
		a.serveUser(w, r, path, now)
		return
	}
	sc, ok := a.book.match(presentedKey(r.Header.Get(a.cfg.KeyHeader)), now)
	switch {
	case !ok && !a.fails.allow(now):
		answer(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed checks: try again later"})
	case !ok:
		a.unauthorized(w, "no valid scope key")
	case sc.OAuthOnly:
		a.unauthorized(w, "this scope takes a sign-in only, not its key")
	case !a.opens(sc, path):
		answer(w, http.StatusForbidden, map[string]string{"error": "the scope does not open this path", "scope": sc.Name})
	default:
		a.allow(w, sc.Name, "")
	}
}

// fromIdentity reports whether a request carries the secret of the edge's token check. Without it, the check does
// not read the user or the grant: an edge that passes a client's own headers on cannot let a client name a user.
func (a *Authz) fromIdentity(r *http.Request) bool {
	id := a.cfg.Identity
	v := r.Header.Values(HeaderIdentity)
	return id != nil && len(v) == 1 && subtle.ConstantTimeCompare([]byte(v[0]), id.Token) == 1
}

// serveUser answers the check of a user that the edge verified. The token must hold the identity's scope, such as
// "sb". It may also name one Switchboard scope, as "sb:<name>". The check then finds the user's scope that opens
// the path. A request has one scope only, so the scope rule holds for each request.
func (a *Authz) serveUser(w http.ResponseWriter, r *http.Request, path string, now time.Time) {
	users, grants := r.Header.Values(gateway.HeaderAgentUser), r.Header.Values(HeaderGrant)
	if len(users) != 1 || !validUser(users[0]) || len(grants) > 1 {
		a.unauthorized(w, "the edge sent no valid user")
		return
	}
	user, base := users[0], a.cfg.Identity.Scope
	var held bool
	var named []string
	for _, g := range strings.Fields(strings.Join(grants, "")) {
		if g == base {
			held = true
		} else if name, ok := strings.CutPrefix(g, base+":"); ok && name != "" {
			named = append(named, name)
		}
	}
	switch {
	case !held:
		a.unauthorized(w, "the token does not hold the scope "+base)
		return
	case len(named) > 1:
		answer(w, http.StatusForbidden, map[string]string{"error": "a token may name one " + base + ":<scope> only"})
		return
	}
	name := ""
	if len(named) == 1 {
		name = named[0]
	} else if a.mixed(user) {
		answer(w, http.StatusForbidden, map[string]string{
			"error": "the scopes of this user together mix web reading with data or git: ask for one scope with " + base + ":<name>",
			"user":  user,
		})
		return
	}
	sc, ok := a.book.forUser(user, name, now, func(sc Scope) bool { return a.opens(sc, path) })
	if !ok {
		answer(w, http.StatusForbidden, map[string]string{"error": "no scope of this user opens this path", "user": user})
		return
	}
	a.allow(w, sc.Name, user)
}

// mixed reports whether the scopes of a user, taken together, break the rule of scopes. A token that names no scope
// reaches each of them, one scope for each request. So one agent could read the web with one request and reach the
// owner's data or git with the next. Such a token must name one scope. A scope that opens nothing does not count.
func (a *Authz) mixed(user string) bool {
	var members []Member
	var profiles []string
	for _, sc := range a.book.all() {
		if !slices.Contains(sc.Users, user) || a.Problem(sc.Members, nil) != "" {
			continue
		}
		granted, _ := a.Grant(sc)
		members, profiles = append(members, sc.Members...), append(profiles, granted...)
	}
	return a.Problem(members, profiles) != ""
}

// allow answers 200 with the scope and the user. The user header is there also when it is empty, so that an edge
// that copies it to the upstream replaces a client's own copy.
func (a *Authz) allow(w http.ResponseWriter, scope, user string) {
	w.Header().Set(gateway.HeaderScope, scope)
	w.Header().Set(gateway.HeaderAgentUser, user)
	body := map[string]string{"scope": scope}
	if user != "" {
		body["user"] = user
	}
	answer(w, http.StatusOK, body)
}

// unauthorized answers 401. With identity, it names the OAuth scope to ask for, as RFC 6750 says.
func (a *Authz) unauthorized(w http.ResponseWriter, why string) {
	if id := a.cfg.Identity; id != nil {
		w.Header().Set("WWW-Authenticate", `Bearer scope="`+id.Scope+`"`)
	}
	answer(w, http.StatusUnauthorized, map[string]string{"error": why})
}

// answer writes a small JSON answer.
func answer(w http.ResponseWriter, status int, v map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
