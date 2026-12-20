package portal

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/authz"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/logtext"
)

// This file changes the scopes of the hub, and sends each gateway the scopes that hold its projects
// (docs/design.md, section 12.3). Each change is in the audit. No answer but the one that makes a key holds it.

// scopeRoutes are the scope endpoints, on the hub only.
func (p *Portal) scopeRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/v1/scopes", p.apiScopes)
	m.HandleFunc("POST /api/v1/scopes", jsonAPI("scope", http.StatusCreated, p.apiCreateScope))
	m.HandleFunc("GET /api/v1/scopes/{scope}", p.apiScope)
	m.HandleFunc("PATCH /api/v1/scopes/{scope}", jsonAPI("scope", http.StatusOK, p.apiUpdateScope))
	m.HandleFunc("DELETE /api/v1/scopes/{scope}", p.apiRemoveScope)
	m.HandleFunc("POST /api/v1/scopes/{scope}/rotate", p.apiRotateScope)
	p.scopePageRoutes(m)
}

// scopeEdit is the body of POST and PATCH /api/v1/scopes. PATCH changes only the fields that it names.
type scopeEdit struct {
	Name     string          `json:"name,omitempty"`
	Members  *[]authz.Member `json:"members,omitempty"`
	Profiles *[]string       `json:"profiles,omitempty"`
	// Users may use the scope with a sign-in that the edge verified. OAuthOnly refuses the scope's key.
	Users     *[]string `json:"users,omitempty"`
	OAuthOnly *bool     `json:"oauthOnly,omitempty"`
}

// initScopes reads the hub and the peers, then the scopes on the hub.
func (p *Portal) initScopes(ctx context.Context, cfg gateway.Config) error {
	if err := p.hubOf(ctx, cfg.Portal); err != nil {
		return err
	}
	if !p.hosts.open {
		return nil
	}
	var identity *authz.Identity
	if id := p.cfg.Identity; id != nil {
		token, err := gateway.ReadSecret(id.TokenFile, "portal identity token")
		if err != nil {
			return err
		}
		identity = &authz.Identity{Token: token, Scope: id.Scope}
	}
	var err error
	p.scopes, err = authz.Open(ctx, p.srv.State(), cfg.StateDir, authz.Config{
		Hosts: hubHosts{p}, Profiles: p.cfg.Profiles, KeyHeader: p.cfg.KeyHeader, Identity: identity, Now: p.opt.Now,
	})
	return err
}

// issued gives a new key with its scope as the API shows it.
func (p *Portal) issued(name, key string) (authz.Issued, error) {
	sc, err := p.scopes.Get(name)
	return authz.Issued{Scope: p.scopes.Info(sc), Key: key}, err
}

// createScope makes a scope with a new key.
func (p *Portal) createScope(ctx context.Context, actor string, name string, members []authz.Member, profiles []string) (authz.Issued, error) {
	key, err := p.scopes.Create(ctx, name, members, profiles)
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.create", Target: name, Detail: membersText(members, profiles)}, "refused", err); err != nil {
		return authz.Issued{}, err
	}
	p.pushHeld(ctx)
	return p.issued(name, key)
}

// membersText names the members and profiles of a scope for the audit.
func membersText(members []authz.Member, profiles []string) string {
	parts := make([]string, 0, len(members)+len(profiles))
	for _, m := range members {
		parts = append(parts, m.String())
	}
	parts = append(parts, profiles...)
	return cmp.Or(strings.Join(parts, ", "), "nothing")
}

// scopeText names what a scope opens and who may use it, for the audit.
func scopeText(sc authz.Scope) string {
	text := membersText(sc.Members, sc.Profiles)
	if len(sc.Users) > 0 {
		text += "; users " + strings.Join(sc.Users, ", ")
	}
	if sc.OAuthOnly {
		text += "; sign-in only"
	}
	return text
}

// updateScope changes the members, the profiles or both of a scope.
func (p *Portal) updateScope(ctx context.Context, actor, name string, edit scopeEdit) (authz.Info, error) {
	sc, err := p.scopes.Update(ctx, name, authz.Edit{Members: edit.Members, Profiles: edit.Profiles, Users: edit.Users, OAuthOnly: edit.OAuthOnly})
	if errors.Is(err, authz.ErrNoScope) {
		return authz.Info{}, err
	}
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.update", Target: name, Detail: scopeText(sc)}, "refused", err); err != nil {
		return authz.Info{}, err
	}
	p.pushHeld(ctx)
	sc, err = p.scopes.Get(name)
	return p.scopes.Info(sc), err
}

// rotateScope gives a scope a new key. The old key stops at once.
func (p *Portal) rotateScope(ctx context.Context, actor, name string) (authz.Issued, error) {
	key, err := p.scopes.Rotate(ctx, name)
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.rotate", Target: name}, "refused", err); err != nil {
		return authz.Issued{}, err
	}
	return p.issued(name, key)
}

// removeScope deletes a scope and its key.
func (p *Portal) removeScope(ctx context.Context, actor, name string) error {
	err := p.scopes.Remove(ctx, name)
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.remove", Target: name}, "refused", err); err == nil {
		p.pushHeld(ctx)
	}
	return err
}

// ownScope makes the scope of a new project, with a key. Its name is the project's, or <host>-<project> when a
// scope has that name.
func (p *Portal) ownScope(ctx context.Context, actor, host, project string) (authz.Issued, error) {
	m := authz.Member{Host: host, Project: project}
	var err error
	for _, name := range []string{project, host + "-" + project} {
		var key string
		key, err = p.scopes.CreateOwn(ctx, name, m)
		if errors.Is(err, authz.ErrExists) || errors.Is(err, authz.ErrName) {
			continue
		}
		if err = p.recordAs(actor, gateway.AuditEntry{Project: project, Action: "scope.create", Target: name, Detail: m.String()}, "refused", err); err != nil {
			return authz.Issued{}, err
		}
		p.pushHeld(ctx)
		return p.issued(name, key)
	}
	return authz.Issued{}, err
}

// dropProject takes a removed project out of each scope, and records each change. The gateway of the project forgot
// it already, so the hub sends no scopes.
func (p *Portal) dropProject(ctx context.Context, actor, host, project string, since time.Time) {
	m := authz.Member{Host: host, Project: project}
	changed, removed, err := p.scopes.DropProject(ctx, m, since)
	if err != nil {
		p.opt.Log.Error("scopes of a removed project", "host", logtext.Clean(host), "project", logtext.Clean(project), "error", logtext.Clean(err.Error()))
		return
	}
	for _, name := range changed {
		p.srv.Audit(gateway.AuditEntry{Actor: actor, Project: project, Action: "scope.update", Target: name, Detail: "project " + m.String() + " is gone"})
	}
	for _, name := range removed {
		p.srv.Audit(gateway.AuditEntry{Actor: actor, Project: project, Action: "scope.remove", Target: name, Detail: "its project " + m.String() + " is gone"})
	}
}

// pruneHost takes out of the scopes each project of a peer that the peer no longer has.
func (p *Portal) pruneHost(ctx context.Context, host string, projects []HostProject, asked time.Time) {
	has := map[string]bool{}
	for _, hp := range projects {
		has[hp.Name] = true
	}
	for _, sc := range p.scopes.All() {
		for _, m := range sc.Members {
			if m.Host == host && !has[m.Project] {
				p.dropProject(ctx, "hub", host, m.Project, asked)
			}
		}
	}
}

// pushHeld sends each gateway the scopes that hold its projects: this gateway at once, and each peer whose last
// answer shows other scopes. A peer that does not answer gets them at its next read.
func (p *Portal) pushHeld(ctx context.Context) {
	if err := p.srv.SetHeldScopes(ctx, p.scopes.Held(p.cfg.Host)); err != nil {
		p.opt.Log.Error("scopes of this host", "error", logtext.Clean(err.Error()))
	}
	for _, pe := range p.peers() {
		token, err := p.tokenOf(pe)
		if err == nil {
			p.sendHeld(ctx, pe, token)
		}
	}
}

// sendHeld sends a peer the scopes that hold its projects, when its last answer shows others.
func (p *Portal) sendHeld(ctx context.Context, pe *peer, token []byte) {
	want := p.scopes.Held(pe.name)
	pe.mu.Lock()
	same, known := maps.EqualFunc(pe.info.Scopes, want, slices.Equal), !pe.contact.IsZero()
	pe.mu.Unlock()
	if same || !known {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	if err := p.putHeld(ctx, pe, token, want); err != nil {
		p.opt.Log.Warn("scopes of a peer", "host", logtext.Clean(pe.name), "error", logtext.Clean(err.Error()))
		return
	}
	pe.mu.Lock()
	pe.info.Scopes = want
	pe.mu.Unlock()
}

func (p *Portal) putHeld(ctx context.Context, pe *peer, token []byte, held map[string][]string) error {
	return p.callPeerWith(ctx, pe, token, hubUser, http.MethodPut, "/api/v1/scopes/held", held, nil, http.StatusNoContent)
}

// apiSetHeld takes, on a peer, the scopes that hold its projects. Only the hub may send them.
func (p *Portal) apiSetHeld(w http.ResponseWriter, r *http.Request) {
	if !viaHub(r.Context()) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only the hub sends the scopes"})
		return
	}
	var held map[string][]string
	if err := decodeJSON(w, r, "scopes", &held); err != nil {
		apiError(w, err)
		return
	}
	answer(w, http.StatusNoContent, nil, badRequestUnless(p.srv.SetHeldScopes(r.Context(), held)))
}

// flushScopes writes the last use of the keys, when one changed.
func (p *Portal) flushScopes(ctx context.Context) {
	if err := p.scopes.Flush(ctx); err != nil {
		p.opt.Log.Error("scopes", "error", logtext.Clean(err.Error()))
	}
}

func (p *Portal) apiScopes(w http.ResponseWriter, _ *http.Request) {
	all := p.scopes.All()
	out := make([]authz.Info, 0, len(all))
	for _, sc := range all {
		out = append(out, p.scopes.Info(sc))
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *Portal) apiScope(w http.ResponseWriter, r *http.Request) {
	sc, err := p.scopes.Get(r.PathValue("scope"))
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p.scopes.Info(sc))
}

func (p *Portal) apiCreateScope(r *http.Request, edit scopeEdit) (any, error) {
	return p.createScope(r.Context(), user(r.Context()), edit.Name, deref(edit.Members), deref(edit.Profiles))
}

// deref gives the slice of a pointer, or nil.
func deref[T any](s *[]T) []T {
	if s == nil {
		return nil
	}
	return *s
}

func (p *Portal) apiUpdateScope(r *http.Request, edit scopeEdit) (any, error) {
	if edit.Name != "" && edit.Name != r.PathValue("scope") {
		return nil, badRequest("the name of a scope cannot change: remove it and add it again")
	}
	return p.updateScope(r.Context(), user(r.Context()), r.PathValue("scope"), edit)
}

func (p *Portal) apiRotateScope(w http.ResponseWriter, r *http.Request) {
	ns, err := p.rotateScope(r.Context(), user(r.Context()), r.PathValue("scope"))
	answer(w, http.StatusCreated, ns, err)
}

func (p *Portal) apiRemoveScope(w http.ResponseWriter, r *http.Request) {
	answer(w, http.StatusNoContent, nil, p.removeScope(r.Context(), user(r.Context()), r.PathValue("scope")))
}
