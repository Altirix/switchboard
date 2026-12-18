package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// This file is the gateway's own check of scopes (docs/design.md, section 12.3). The hub keeps the scopes and their
// keys, and the edge asks the hub whether a key opens a path. The edge then names the scope in X-Switchboard-Scope.
// The gateway checks again that the scope holds the project, in case the edge is wrong. It knows only which scopes
// hold its projects, never a key or a hash.

// HeaderScope is the scope that the edge's check found for the request's key. The gateway reads it only from
// trustedProxies.
const HeaderScope = "X-Switchboard-Scope"

// The values of Config.Scopes.
const (
	// ScopesOptional keeps the behaviour of a gateway without scopes for a request with no scope. A request with a
	// scope must still name one that holds the project. This is the default, so that an upgrade breaks nothing.
	ScopesOptional = "optional"
	// ScopesRequired refuses each request without a scope from the edge.
	ScopesRequired = "required"
)

// ScopePrefix starts the client name and the audit actor of a session that a scope opened.
const ScopePrefix = "scope:"

// scopeContext is the context key of the request's scope.
type scopeContext struct{}

// errScope is the refusal of a request whose scope does not hold the project.
var errScope = errors.New("this project needs a scope from the edge that holds it")

// scopeBook holds which scopes hold each project of this gateway, as the hub last sent it.
type scopeBook struct {
	path string
	mu   sync.Mutex
	held map[string][]string
}

type scopesFile struct {
	Version int                 `json:"version"`
	Held    map[string][]string `json:"held"`
}

func scopesPath(stateDir string) string { return filepath.Join(stateDir, "scopes-held.json") }

// loadScopes reads the scopes that the hub last sent. A missing file means no scope holds a project yet.
func loadScopes(stateDir string) (*scopeBook, error) {
	b := &scopeBook{path: scopesPath(stateDir), held: map[string][]string{}}
	raw, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scopes: %w", err)
	}
	var f scopesFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("scopes: %w", err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("scopes: version %d is not known", f.Version)
	}
	if f.Held != nil {
		b.held = f.Held
	}
	return b, nil
}

// HeldScopes gives the scopes that hold each project, as the hub last sent them.
func (s *Server) HeldScopes() map[string][]string {
	b := s.scopes
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.held)
}

// SetHeldScopes keeps the scopes that hold each project, from the hub. It writes them to the state folder, so that
// a restart keeps them until the hub sends them again. A session whose scope no longer holds its project ends.
func (s *Server) SetHeldScopes(held map[string][]string) error {
	clean := map[string][]string{}
	for project, scopes := range held {
		if !ValidName(project) {
			return fmt.Errorf("scopes: project name %q is not valid", project)
		}
		for _, sc := range scopes {
			if !ValidName(sc) {
				return fmt.Errorf("scopes: scope name %q is not valid", sc)
			}
		}
		if len(scopes) > 0 {
			sorted := slices.Clone(scopes)
			slices.Sort(sorted)
			clean[project] = slices.Compact(sorted)
		}
	}
	b := s.scopes
	b.mu.Lock()
	err := b.save(clean)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	for _, sess := range s.all() {
		if sess.scope == "" || s.holds(sess.project.Name, sess.scope) {
			continue
		}
		// The session is ending when SetHeldScopes returns, and its process stops in the background.
		if proc, stream, ok := sess.startEnd("scope changed"); ok {
			s.ending.Go(func() { sess.finishEnd("scope changed", proc, stream, nil) })
		}
	}
	return nil
}

// save writes held when it changed. It needs b.mu.
func (b *scopeBook) save(held map[string][]string) error {
	if maps.EqualFunc(b.held, held, slices.Equal) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return fmt.Errorf("scopes: %w", err)
	}
	if err := writeJSONFile(b.path, scopesFile{Version: 1, Held: held}); err != nil {
		return err
	}
	b.held = held
	return nil
}

// forget drops the scopes of a removed project, so that a new project with its name is in no scope.
func (b *scopeBook) forget(project string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	held := maps.Clone(b.held)
	delete(held, project)
	return b.save(held)
}

// holds reports whether a scope holds a project.
func (s *Server) holds(project, scope string) bool {
	b := s.scopes
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(b.held[project], scope)
}

// scopeOf checks the scope of a request to a project. It gives the scope, or "" for a request without one when
// scopes are optional. A request for a session must come with the scope that opened the session.
func (s *Server) scopeOf(r *http.Request, p *project) (string, error) {
	scope := ""
	if v := r.Header.Get(HeaderScope); v != "" && FromPrefixes(r, s.edge) {
		scope = v
	}
	switch {
	case scope == "" && s.cfg.Scopes == ScopesRequired:
		return "", errScope
	case scope != "" && !s.holds(p.Name, scope):
		return "", errScope
	}
	if sid := r.Header.Get(HeaderSession); sid != "" {
		if sess := s.session(sid); sess != nil && sess.scope != scope {
			return "", errScope
		}
	}
	return scope, nil
}

// refuseScope answers a request whose scope does not hold the project. It says the same for each cause.
func refuseScope(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, nil, CodeNoScope, errScope.Error())
}
