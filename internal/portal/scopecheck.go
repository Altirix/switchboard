package portal

import (
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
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
func (p *Portal) opens(sc storedScope, path string) bool {
	for _, m := range sc.Members {
		f := p.facts(m.Host)
		base := f.prefix + "/" + m.Project + "/"
		if f.known && strings.HasPrefix(path, base) && (m.Host == p.cfg.Host || !p.contested(m.Host, base)) {
			return true
		}
	}
	granted, _ := p.grant(sc)
	for _, name := range granted {
		for _, re := range p.profilePaths[name] {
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
func (p *Portal) contested(host, base string) bool {
	nests := func(a, b string) bool { return strings.HasPrefix(a, b) || strings.HasPrefix(b, a) }
	others := append([]string{p.cfg.Host}, slices.Collect(maps.Keys(p.peers()))...)
	for _, other := range others {
		if other == host {
			continue
		}
		f := p.facts(other)
		for name := range f.projects {
			if nests(base, f.prefix+"/"+name+"/") {
				return true
			}
		}
	}
	for _, pr := range p.cfg.Profiles {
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

// scopeCheck answers the edge's check. It needs the edge's address, as the portal does, but no signed-in user.
func (p *Portal) scopeCheck(w http.ResponseWriter, r *http.Request) {
	sc, ok := p.scopes.match(presentedKey(r.Header.Get(p.cfg.KeyHeader)), p.opt.Now())
	switch {
	case !ok && !p.checks.allow(p.opt.Now()):
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed checks: try again later"})
	case !ok:
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "no valid scope key"})
	case !p.opens(sc, cleanPath(r.Header.Get(HeaderOriginalURI))):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "the scope does not open this path", "scope": sc.Name})
	default:
		w.Header().Set(gateway.HeaderScope, sc.Name)
		writeJSON(w, http.StatusOK, map[string]string{"scope": sc.Name})
	}
}
