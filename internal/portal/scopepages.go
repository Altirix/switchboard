package portal

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the Scopes pages of the hub (docs/portal.md, PF16). A new key is shown in the answer to the form
// that made it, and nowhere else: no redirect or link holds it.

func (p *Portal) scopePageRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /scopes", p.scopesPage)
	m.HandleFunc("POST /scopes", p.createScopeForm)
	m.HandleFunc("GET /scopes/{scope}", p.scopePage)
	m.HandleFunc("POST /scopes/{scope}/edit", p.editScopeForm)
	m.HandleFunc("POST /scopes/{scope}/rotate", p.rotateScopeForm)
	m.HandleFunc("POST /scopes/{scope}/remove", p.removeScopeForm)
}

// profileRow is a profile as the scope forms show it.
type profileRow struct {
	Name string
	gateway.Profile
}

// memberChoice is a project that a scope may hold, as the scope forms show it.
type memberChoice struct {
	ScopeMember
	Kind string
}

// choices gives the projects and the profiles that the scope forms offer.
func (p *Portal) choices() ([]memberChoice, []profileRow) {
	var members []memberChoice
	for _, host := range p.hostsOf() {
		f := p.facts(host)
		for _, name := range slices.Sorted(maps.Keys(f.projects)) {
			members = append(members, memberChoice{ScopeMember: ScopeMember{Host: host, Project: name}, Kind: f.projects[name].Kind})
		}
	}
	profiles := make([]profileRow, 0, len(p.cfg.Profiles))
	for _, name := range slices.Sorted(maps.Keys(p.cfg.Profiles)) {
		profiles = append(profiles, profileRow{Name: name, Profile: p.cfg.Profiles[name]})
	}
	return members, profiles
}

// formMembers reads the ticked projects of a scope form: each is host/project.
func formMembers(r *http.Request) []ScopeMember {
	_ = r.ParseForm()
	var out []ScopeMember
	for _, v := range r.PostForm["member"] {
		if host, project, ok := strings.Cut(v, "/"); ok {
			out = append(out, ScopeMember{Host: host, Project: project})
		}
	}
	return out
}

// scopeForm is what a scope form shows again after a refusal.
type scopeForm struct {
	Name     string
	Members  []ScopeMember
	Profiles []string
	Problem  string
}

// Has reports whether the form holds a member, as host/project, or a profile.
func (f scopeForm) Has(v string) bool {
	return slices.Contains(f.Profiles, v) || slices.ContainsFunc(f.Members, func(m ScopeMember) bool { return m.String() == v })
}

func (p *Portal) scopesPage(w http.ResponseWriter, r *http.Request) {
	p.renderScopes(w, r, http.StatusOK, scopeForm{})
}

func (p *Portal) renderScopes(w http.ResponseWriter, r *http.Request, status int, form scopeForm) {
	all := p.scopes.all()
	rows := make([]ScopeInfo, 0, len(all))
	for _, sc := range all {
		rows = append(rows, p.info(sc))
	}
	members, profiles := p.choices()
	p.render(w, r, status, "scopes", "Scopes", "scopes", map[string]any{
		"Scopes": rows, "Members": members, "Profiles": profiles, "Form": form,
	})
}

func (p *Portal) createScopeForm(w http.ResponseWriter, r *http.Request) {
	form := scopeForm{Name: strings.TrimSpace(r.PostFormValue("name")), Members: formMembers(r), Profiles: r.PostForm["profile"]}
	ns, err := p.createScope(r.Context(), user(r.Context()), form.Name, form.Members, form.Profiles, nil)
	if err != nil {
		form.Problem = strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")
		p.renderScopes(w, r, scopeStatus(err), form)
		return
	}
	p.showKey(w, r, ns, "The scope was added.")
}

// showKey shows a new key once.
func (p *Portal) showKey(w http.ResponseWriter, r *http.Request, ns NewScope, title string) {
	addresses := make([]string, 0, len(ns.Scope.Members))
	for _, m := range ns.Scope.Members {
		f := p.facts(m.Host)
		addresses = append(addresses, p.publicBase(m.Host, f)+"/"+m.Project+"/mcp")
	}
	p.render(w, r, http.StatusOK, "scopekey", "Key of "+ns.Scope.Name, "scopes", map[string]any{
		"Scope": ns.Scope, "Key": ns.Key, "Title": title, "Addresses": addresses, "Header": p.cfg.KeyHeader,
	})
}

// publicBase gives the address that agents use for a host: its mcpBase, or the portal's placeholder.
func (p *Portal) publicBase(host string, f hostFacts) string {
	if host == p.cfg.Host {
		return p.mcpBase()
	}
	pe := p.peers()[host]
	if pe != nil {
		pe.mu.Lock()
		base := pe.info.MCPBase
		pe.mu.Unlock()
		if base != "" {
			return strings.TrimSuffix(base, "/")
		}
	}
	return "https://<edge>" + f.prefix
}

func (p *Portal) scopePage(w http.ResponseWriter, r *http.Request) {
	sc, err := p.scopes.get(r.PathValue("scope"))
	if err != nil {
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "scopes", "That scope does not exist.")
		return
	}
	p.renderScope(w, r, http.StatusOK, sc, scopeForm{Name: sc.Name, Members: sc.Members, Profiles: sc.Profiles})
}

func (p *Portal) renderScope(w http.ResponseWriter, r *http.Request, status int, sc storedScope, form scopeForm) {
	members, profiles := p.choices()
	info := p.info(sc)
	opens := make([]string, 0, len(info.Members)+len(info.Granted))
	for _, m := range info.Members {
		opens = append(opens, m.String())
	}
	opens = append(opens, info.Granted...)
	p.render(w, r, status, "scope", sc.Name, "scopes", map[string]any{
		"S": info, "Opens": opens, "Members": members, "Profiles": profiles, "Form": form,
		"Recent": p.srv.AuditTail(10, func(e gateway.AuditEntry) bool {
			return strings.HasPrefix(e.Action, "scope.") && e.Target == sc.Name || e.Actor == gateway.ScopePrefix+sc.Name
		}),
	})
}

func (p *Portal) editScopeForm(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("scope")
	members, profiles := formMembers(r), r.PostForm["profile"]
	if _, err := p.updateScope(r.Context(), user(r.Context()), name, scopeEdit{Members: &members, Profiles: &profiles}); err != nil {
		sc, gerr := p.scopes.get(name)
		if gerr != nil {
			p.render(w, r, http.StatusNotFound, "notfound", "Not found", "scopes", "That scope does not exist.")
			return
		}
		p.renderScope(w, r, scopeStatus(err), sc, scopeForm{Name: name, Members: members, Profiles: profiles, Problem: strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")})
		return
	}
	p.redirect(w, r, "/scopes/"+url.PathEscape(name), "scope-updated")
}

func (p *Portal) rotateScopeForm(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("scope")
	if r.PostFormValue("confirm") != name {
		p.redirect(w, r, "/scopes/"+url.PathEscape(name), "name-mismatch")
		return
	}
	ns, err := p.rotateScope(user(r.Context()), name)
	if err != nil {
		p.redirect(w, r, "/scopes", "not-found")
		return
	}
	p.showKey(w, r, ns, "A new key for "+ns.Scope.Name+".")
}

func (p *Portal) removeScopeForm(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("scope")
	switch {
	case r.PostFormValue("confirm") != name:
		p.redirect(w, r, "/scopes/"+url.PathEscape(name), "name-mismatch")
	case p.removeScope(r.Context(), user(r.Context()), name) != nil:
		p.redirect(w, r, "/scopes", "not-found")
	default:
		p.redirect(w, r, "/scopes", "scope-removed")
	}
}

// scopeNeeds are the overview's items for the scopes whose check opens fewer profiles than they name.
func (p *Portal) scopeNeeds() []need {
	if p.scopes == nil {
		return nil
	}
	var needs []need
	for _, sc := range p.scopes.all() {
		if _, problem := p.grant(sc); problem != "" {
			needs = append(needs, need{
				Tone: "danger", Label: "Scope", Title: "Scope " + sc.Name + " does not open all its profiles",
				Text: problem, Link: "/scopes/" + url.PathEscape(sc.Name), LinkText: "Open scope",
			})
		}
	}
	return needs
}
