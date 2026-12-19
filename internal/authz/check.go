package authz

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the edge's check of a scope key (docs/gateway.md, section 10.4). For each agent request, the edge
// asks the hub whether the key opens the request's path. The answer is 200 with the scope, 401 for no key or a bad
// key, and 403 for a good key on a path that its scope does not open. It starts no session and writes no file.

const (
	// CheckPath is the path of the check on the hub's portal listener. No host name can start with "_".
	CheckPath = "/_scope/check"
	// HeaderOriginalURI is the path of the agent's request, as the edge sends it. The docs write it X-Original-URI.
	HeaderOriginalURI = "X-Original-Uri"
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
	sc, ok := a.book.match(presentedKey(r.Header.Get(a.cfg.KeyHeader)), now)
	switch {
	case !ok && !a.fails.allow(now):
		answer(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed checks: try again later"})
	case !ok:
		answer(w, http.StatusUnauthorized, map[string]string{"error": "no valid scope key"})
	case !a.opens(sc, cleanPath(r.Header.Get(HeaderOriginalURI))):
		answer(w, http.StatusForbidden, map[string]string{"error": "the scope does not open this path", "scope": sc.Name})
	default:
		w.Header().Set(gateway.HeaderScope, sc.Name)
		answer(w, http.StatusOK, map[string]string{"scope": sc.Name})
	}
}

// answer writes a small JSON answer.
func answer(w http.ResponseWriter, status int, v map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
