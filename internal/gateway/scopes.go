package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/Altirix/switchboard/internal/names"
	"github.com/Altirix/switchboard/internal/state"
)

// This file is the gateway's own check of scopes (docs/design.md, section 12.3). The hub keeps the scopes and their
// keys, and the edge asks the hub whether a key opens a path. The edge then names the scope in X-Switchboard-Scope.
// The gateway checks again that the scope holds the project, in case the edge is wrong. It knows only which scopes
// hold its projects, never a key or a hash.

// HeaderScope is the scope that the edge's check found for the request's key. The gateway reads it only from
// trustedProxies.
const HeaderScope = "X-Switchboard-Scope"

// HeaderAgentUser is the user that the edge verified for the request, such as the subject of an OAuth token. The
// hub's check names it, and the gateway reads it only from trustedProxies with a scope. It records the user in the
// audit, and can count sessions by user (Config.SessionsPerClientBy).
const HeaderAgentUser = "X-Switchboard-User"

// The values of Config.Scopes.
const (
	// ScopesOptional keeps the behaviour of a gateway without scopes for a request with no scope. A request with a
	// scope must still name one that holds the project. This is the default, so that an upgrade breaks nothing.
	ScopesOptional = "optional"
	// ScopesRequired refuses each request without a scope from the edge.
	ScopesRequired = "required"
)

// The values of Config.SessionsPerClientBy.
const (
	ClientByName = "client"
	ClientByUser = "user"
)

// maxUser is the longest user that the gateway takes from the edge, as the hub's check does.
const maxUser = 200

// ScopePrefix starts the client name and the audit actor of a session that a scope opened.
const ScopePrefix = "scope:"

// errScope is the refusal of a request whose scope does not hold the project.
var errScope = errors.New("this project needs a scope from the edge that holds it")

// scopeBook holds which scopes hold each project of this gateway, as the hub last sent it.
// heldScopes holds the scopes that hold each project, by project name, as the hub last sent them.
var heldScopes state.Coll[[]string] = state.ProjectScope + "held-scopes"

// loadScopes moves an old scopes-held.json into the store.
func loadScopes(ctx context.Context, st *state.Store, stateDir string) error {
	return st.Import(ctx, stateDir, "scopes-held.json", func(tx *state.Tx, b []byte) error {
		var f struct {
			Held map[string][]string `json:"held"`
		}
		if err := decodeV1(b, "scopes", &f); err != nil {
			return err
		}
		for project, scopes := range f.Held {
			if err := heldScopes.Put(tx, project, scopes); err != nil {
				return err
			}
		}
		return nil
	})
}

// HeldScopes gives the scopes that hold each project. A store that cannot be read gives none.
func (s *Server) HeldScopes() map[string][]string {
	held, err := heldScopes.ReadAll(s.base, s.opt.State, "")
	if err != nil {
		s.opt.Log.Error("cannot read the held scopes", "error", err.Error())
	}
	return held
}

// SetHeldScopes replaces the scopes that hold each project, as the hub sends them. A live session whose scope no
// longer holds its project ends.
func (s *Server) SetHeldScopes(ctx context.Context, held map[string][]string) error {
	clean, err := cleanHeld(held)
	if err != nil {
		return err
	}
	err = s.opt.State.Update(ctx, func(tx *state.Tx) error {
		if err := heldScopes.DeletePrefix(tx, ""); err != nil {
			return err
		}
		for project, scopes := range clean {
			if err := heldScopes.Put(tx, project, scopes); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, sess := range s.all() {
		if sess.edge.scope == "" || slices.Contains(clean[sess.project.Name], sess.edge.scope) {
			continue
		}
		sess.endLater("scope changed")
	}
	return nil
}

// holds reports whether a scope holds a project.
// cleanHeld checks the names of held scopes, and sorts each list without repeats. A project with no scope is left
// out.
func cleanHeld(held map[string][]string) (map[string][]string, error) {
	clean := map[string][]string{}
	for project, scopes := range held {
		if !names.Valid(project) {
			return nil, fmt.Errorf("scopes: project name %q is not valid", project)
		}
		if i := slices.IndexFunc(scopes, func(sc string) bool { return !names.Valid(sc) }); i >= 0 {
			return nil, fmt.Errorf("scopes: scope name %q is not valid", scopes[i])
		}
		if len(scopes) > 0 {
			sorted := slices.Clone(scopes)
			slices.Sort(sorted)
			clean[project] = slices.Compact(sorted)
		}
	}
	return clean, nil
}

func (s *Server) holds(ctx context.Context, project, scope string) bool {
	held, _, err := heldScopes.Read(ctx, s.opt.State, project)
	return err == nil && slices.Contains(held, scope)
}

// caller is who the edge says sends a request: the scope of X-Switchboard-Scope, the client of X-MCP-Client and
// the user of X-Switchboard-User. Each is "" when the request has none, or when it does not come from
// trustedProxies. The user is "" also without a scope: only the hub's check names a user, with a scope.
type caller struct {
	scope, client, user string
}

// named reports whether the edge named the caller. Only such a name counts for maxSessionsPerClient.
func (c caller) named() bool { return c.scope != "" || c.client != "" }

// callerOf reads the edge's headers of a request. A header that the edge sets must come once: a second value may be
// the agent's own, which an edge that adds its value and does not replace the agent's would pass on.
func (s *Server) callerOf(r *http.Request) (caller, error) {
	if !FromPrefixes(r, s.edge) {
		return caller{}, nil
	}
	var c caller
	for _, h := range []struct {
		name string
		to   *string
	}{{HeaderScope, &c.scope}, {HeaderClient, &c.client}, {HeaderAgentUser, &c.user}} {
		switch v := r.Header.Values(h.name); len(v) {
		case 0:
		case 1:
			*h.to = v[0]
		default:
			return caller{}, fmt.Errorf("the header %s comes more than once", h.name)
		}
	}
	c.client = bounded(c.client, maxClient)
	if c.scope == "" || len(c.user) > maxUser {
		c.user = ""
	}
	return c, nil
}

// admits reports whether the caller's scope lets it reach the project, or nil for no project: a scope must hold the
// project, and a request without one passes only when scopes are optional. With trustedProxies, a request that does
// not come from the edge never passes: the edge's check of the key is the only way in, also with optional scopes.
func (s *Server) admits(ctx context.Context, r *http.Request, c caller, p *project) bool {
	if len(s.edge) > 0 && !FromPrefixes(r, s.edge) {
		return false
	}
	if c.scope == "" {
		return s.cfg.Scopes != ScopesRequired
	}
	return p != nil && s.holds(ctx, p.Name, c.scope)
}

// refuseScope answers a request whose scope does not hold the project. It says the same for each cause.
func refuseScope(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, nil, CodeNoScope, errScope.Error())
}
