package portal

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/names"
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

// initScopes reads the hub and the peers, then the scopes on the hub, and makes the regexps of the profiles' paths.
func (p *Portal) initScopes(ctx context.Context, cfg gateway.Config) error {
	if err := p.hubOf(ctx, cfg.Portal); err != nil {
		return err
	}
	p.profilePaths = compileProfiles(cfg.Portal.Profiles)
	p.cfg.KeyHeader = cmp.Or(p.cfg.KeyHeader, "Authorization")
	if !p.hosts.open {
		return nil
	}
	var err error
	p.scopes, err = loadScopes(ctx, p.srv.State(), cfg.StateDir)
	return err
}

// info gives a scope as the API shows it.
func (p *Portal) info(sc storedScope) ScopeInfo {
	granted, problem := p.grant(sc)
	return ScopeInfo{
		Name: sc.Name, Members: orEmpty(sc.Members), Profiles: orEmpty(sc.Profiles), Own: sc.Own != nil,
		Created: sc.Created, LastUsed: sc.LastUsed, Granted: granted, Problem: problem,
	}
}

// createScope makes a scope with a new key. own names the project that the scope is made for, or is nil.
func (p *Portal) createScope(ctx context.Context, actor string, name string, members []ScopeMember, profiles []string, own *ScopeMember) (NewScope, error) {
	key, err := p.storeScope(ctx, name, members, profiles, own)
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.create", Target: name, Detail: membersText(members, profiles)}, "refused", err); err != nil {
		return NewScope{}, err
	}
	p.pushHeld(ctx)
	stored, err := p.scopes.get(name)
	return NewScope{Scope: p.info(stored), Key: key}, err
}

// storeScope checks a new scope and stores it with a new key.
// It gives the key, which the hub does not keep.
func (p *Portal) storeScope(ctx context.Context, name string, members []ScopeMember, profiles []string, own *ScopeMember) (string, error) {
	if !names.Valid(name) {
		return "", errScopeName
	}
	members, profiles, err := p.checkScope(members, profiles)
	if err != nil {
		return "", err
	}
	key, hash, err := newKey()
	if err != nil {
		return "", err
	}
	now := p.opt.Now().UTC().Truncate(time.Second)
	sc := &storedScope{Name: name, Members: members, Profiles: profiles, Own: own, Hash: hash, Created: now, Added: map[string]time.Time{}}
	for _, m := range members {
		sc.Added[m.String()] = now
	}
	return key, p.scopes.change(ctx, func(scopes map[string]*storedScope) error {
		if _, ok := scopes[name]; ok {
			return errScopeExists
		}
		scopes[name] = sc
		return nil
	})
}

// membersText names the members and profiles of a scope for the audit.
func membersText(members []ScopeMember, profiles []string) string {
	parts := make([]string, 0, len(members)+len(profiles))
	for _, m := range members {
		parts = append(parts, m.String())
	}
	parts = append(parts, profiles...)
	return cmp.Or(strings.Join(parts, ", "), "nothing")
}

// updateScope changes the members, the profiles or both of a scope.
func (p *Portal) updateScope(ctx context.Context, actor, name string, edit scopeEdit) (ScopeInfo, error) {
	old, err := p.scopes.get(name)
	if err != nil {
		return ScopeInfo{}, err
	}
	members, profiles := old.Members, old.Profiles
	if edit.Members != nil {
		members = *edit.Members
	}
	if edit.Profiles != nil {
		profiles = *edit.Profiles
	}
	members, profiles, err = p.checkScope(members, profiles)
	if err == nil {
		err = p.scopes.change(ctx, func(scopes map[string]*storedScope) error {
			sc := scopes[name]
			if sc == nil {
				return errNoScope
			}
			now := p.opt.Now().UTC().Truncate(time.Second)
			for _, m := range members {
				if !slices.Contains(sc.Members, m) {
					if sc.Added == nil {
						sc.Added = map[string]time.Time{}
					}
					sc.Added[m.String()] = now
				}
			}
			sc.Members, sc.Profiles = members, profiles
			return nil
		})
	}
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.update", Target: name, Detail: membersText(members, profiles)}, "refused", err); err != nil {
		return ScopeInfo{}, err
	}
	p.pushHeld(ctx)
	sc, err := p.scopes.get(name)
	return p.info(sc), err
}

// rotateScope gives a scope a new key. The old key stops at once.
func (p *Portal) rotateScope(ctx context.Context, actor, name string) (NewScope, error) {
	key, hash, err := newKey()
	if err != nil {
		return NewScope{}, err
	}
	err = p.scopes.change(ctx, func(scopes map[string]*storedScope) error {
		sc := scopes[name]
		if sc == nil {
			return errNoScope
		}
		sc.Hash, sc.Created, sc.LastUsed = hash, p.opt.Now().UTC().Truncate(time.Second), time.Time{}
		return nil
	})
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.rotate", Target: name}, "refused", err); err != nil {
		return NewScope{}, err
	}
	sc, err := p.scopes.get(name)
	return NewScope{Scope: p.info(sc), Key: key}, err
}

// removeScope deletes a scope and its key.
func (p *Portal) removeScope(ctx context.Context, actor, name string) error {
	err := p.scopes.change(ctx, func(scopes map[string]*storedScope) error {
		if scopes[name] == nil {
			return errNoScope
		}
		delete(scopes, name)
		return nil
	})
	if err = p.recordAs(actor, gateway.AuditEntry{Action: "scope.remove", Target: name}, "refused", err); err == nil {
		p.pushHeld(ctx)
	}
	return err
}

// ownScope makes the scope of a new project, with a key. Its name is the project's, or <host>-<project> when a
// scope has that name.
func (p *Portal) ownScope(ctx context.Context, actor, host, project string) (NewScope, error) {
	m := ScopeMember{Host: host, Project: project}
	var err error
	for _, name := range []string{project, host + "-" + project} {
		var ns NewScope
		ns, err = p.createOwn(ctx, actor, name, m)
		if !errors.Is(err, errScopeExists) && !errors.Is(err, errScopeName) {
			return ns, err
		}
	}
	return NewScope{}, err
}

// createOwn makes the scope of a new project. The hub may not have read a new project of a peer yet, so it does not
// check the member: the peer just made it, and a scope with one project and no profile keeps the rule.
func (p *Portal) createOwn(ctx context.Context, actor, name string, m ScopeMember) (NewScope, error) {
	if !names.Valid(name) {
		return NewScope{}, errScopeName
	}
	key, hash, err := newKey()
	if err != nil {
		return NewScope{}, err
	}
	now := p.opt.Now().UTC().Truncate(time.Second)
	sc := &storedScope{Name: name, Members: []ScopeMember{m}, Own: &m, Hash: hash, Created: now, Added: map[string]time.Time{m.String(): now}}
	err = p.scopes.change(ctx, func(scopes map[string]*storedScope) error {
		if _, ok := scopes[name]; ok {
			return errScopeExists
		}
		scopes[name] = sc
		return nil
	})
	if errors.Is(err, errScopeExists) {
		return NewScope{}, err
	}
	if err = p.recordAs(actor, gateway.AuditEntry{Project: m.Project, Action: "scope.create", Target: name, Detail: m.String()}, "refused", err); err != nil {
		return NewScope{}, err
	}
	p.pushHeld(ctx)
	return NewScope{Scope: p.info(*sc), Key: key}, nil
}

// dropProject takes a removed project out of each scope. A scope made for it that holds nothing else goes too. It
// takes out only a member added before since, so that a read of a peer that started before a new project does not
// remove it. The gateway of the project forgot it already, so the hub sends no scopes.
func (p *Portal) dropProject(ctx context.Context, actor, host, project string, since time.Time) {
	m := ScopeMember{Host: host, Project: project}
	var changed, removed []string
	err := p.scopes.change(ctx, func(scopes map[string]*storedScope) error {
		for name, sc := range scopes {
			if !slices.Contains(sc.Members, m) || sc.Added[m.String()].After(since) {
				continue
			}
			sc.Members = slices.DeleteFunc(sc.Members, func(x ScopeMember) bool { return x == m })
			delete(sc.Added, m.String())
			if sc.Own != nil && *sc.Own == m && len(sc.Members) == 0 {
				delete(scopes, name)
				removed = append(removed, name)
				continue
			}
			changed = append(changed, name)
		}
		return nil
	})
	if err != nil {
		p.opt.Log.Error("scopes of a removed project", "host", logtext.Clean(host), "project", logtext.Clean(project), "error", logtext.Clean(err.Error()))
		return
	}
	for _, name := range slices.Sorted(slices.Values(changed)) {
		p.srv.Audit(gateway.AuditEntry{Actor: actor, Project: project, Action: "scope.update", Target: name, Detail: "project " + m.String() + " is gone"})
	}
	for _, name := range slices.Sorted(slices.Values(removed)) {
		p.srv.Audit(gateway.AuditEntry{Actor: actor, Project: project, Action: "scope.remove", Target: name, Detail: "its project " + m.String() + " is gone"})
	}
}

// pruneHost takes out of the scopes each project of a peer that the peer no longer has.
func (p *Portal) pruneHost(ctx context.Context, host string, projects []HostProject, asked time.Time) {
	has := map[string]bool{}
	for _, hp := range projects {
		has[hp.Name] = true
	}
	for _, sc := range p.scopes.all() {
		for _, m := range sc.Members {
			if m.Host == host && !has[m.Project] {
				p.dropProject(ctx, "hub", host, m.Project, asked)
			}
		}
	}
}

// heldFor gives the scopes that hold each project of a host.
func (p *Portal) heldFor(host string) map[string][]string {
	held := map[string][]string{}
	for _, sc := range p.scopes.all() {
		for _, m := range sc.Members {
			if m.Host == host {
				held[m.Project] = append(held[m.Project], sc.Name)
			}
		}
	}
	return held
}

// pushHeld sends each gateway the scopes that hold its projects: this gateway at once, and each peer whose last
// answer shows other scopes. A peer that does not answer gets them at its next read.
func (p *Portal) pushHeld(ctx context.Context) {
	if err := p.srv.SetHeldScopes(ctx, p.heldFor(p.cfg.Host)); err != nil {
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
	want := p.heldFor(pe.name)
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
	body, err := json.Marshal(held)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, pe.base.JoinPath("/api/v1/scopes/held").String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderUser, hubUser)
	req.Header.Set(HeaderHub, p.cfg.Host)
	req.Header.Set(HeaderRequest, "1")
	resp, err := p.opt.Client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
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
	if err := p.scopes.flush(ctx); err != nil {
		p.opt.Log.Error("scopes", "error", logtext.Clean(err.Error()))
	}
}

func (p *Portal) apiScopes(w http.ResponseWriter, _ *http.Request) {
	all := p.scopes.all()
	out := make([]ScopeInfo, 0, len(all))
	for _, sc := range all {
		out = append(out, p.info(sc))
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *Portal) apiScope(w http.ResponseWriter, r *http.Request) {
	sc, err := p.scopes.get(r.PathValue("scope"))
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p.info(sc))
}

func (p *Portal) apiCreateScope(r *http.Request, edit scopeEdit) (any, error) {
	return p.createScope(r.Context(), user(r.Context()), edit.Name, deref(edit.Members), deref(edit.Profiles), nil)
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
