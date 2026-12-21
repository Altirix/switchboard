package portal

import (
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/authz"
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
	authz.Member
	Kind string
}

// choices gives the projects and the profiles that the scope forms offer.
func (p *Portal) choices() ([]memberChoice, []profileRow) {
	var members []memberChoice
	for _, host := range p.hostsOf() {
		f := p.facts(host)
		for _, name := range slices.Sorted(maps.Keys(f.Projects)) {
			members = append(members, memberChoice{Member: authz.Member{Host: host, Project: name}, Kind: f.Projects[name].Kind})
		}
	}
	profiles := make([]profileRow, 0, len(p.cfg.Profiles))
	for _, name := range slices.Sorted(maps.Keys(p.cfg.Profiles)) {
		profiles = append(profiles, profileRow{Name: name, Profile: p.cfg.Profiles[name]})
	}
	return members, profiles
}

// formMembers reads the ticked projects of a scope form: each is host/project.
func formMembers(r *http.Request) []authz.Member {
	_ = r.ParseForm()
	var out []authz.Member
	for _, v := range r.PostForm["member"] {
		if host, project, ok := strings.Cut(v, "/"); ok {
			out = append(out, authz.Member{Host: host, Project: project})
		}
	}
	return out
}

// scopeForm is what a scope form shows again after a refusal.
type scopeForm struct {
	Name     string
	Members  []authz.Member
	Profiles []string
	// Users is the text of the users field: one user per line.
	Users     string
	OAuthOnly bool
	Problem   string
	// UsersProblem is a refusal of the users, which the form shows at that field.
	UsersProblem string
}

// formUsers reads the users field of a scope form: one user per line, blank lines left out.
func formUsers(text string) []string {
	users := []string{}
	for line := range strings.Lines(text) {
		if u := strings.TrimSpace(line); u != "" {
			users = append(users, u)
		}
	}
	return users
}

// Has reports whether the form holds a member, as host/project, or a profile.
func (f scopeForm) Has(v string) bool {
	return slices.Contains(f.Profiles, v) || slices.ContainsFunc(f.Members, func(m authz.Member) bool { return m.String() == v })
}

func (p *Portal) scopesPage(w http.ResponseWriter, r *http.Request) {
	p.renderScopes(w, r, http.StatusOK, scopeForm{})
}

func (p *Portal) renderScopes(w http.ResponseWriter, r *http.Request, status int, form scopeForm) {
	members, profiles := p.choices()
	p.render(w, r, status, "scopes", "Scopes", "scopes", map[string]any{
		"Scopes": p.scopes.Infos(), "Members": members, "Profiles": profiles, "Form": form,
	})
}

func (p *Portal) createScopeForm(w http.ResponseWriter, r *http.Request) {
	form := scopeForm{Name: strings.TrimSpace(r.PostFormValue("name")), Members: formMembers(r), Profiles: r.PostForm["profile"]}
	ns, err := p.createScope(r.Context(), user(r.Context()), form.Name, form.Members, form.Profiles)
	if err != nil {
		form.Problem = problemText(err)
		p.renderScopes(w, r, statusOf(err), form)
		return
	}
	p.showKey(w, r, ns, "The scope was added.")
}

// showKey shows a new key once.
func (p *Portal) showKey(w http.ResponseWriter, r *http.Request, ns authz.Issued, title string) {
	addresses := make([]string, 0, len(ns.Scope.Members))
	for _, m := range ns.Scope.Members {
		f := p.facts(m.Host)
		addresses = append(addresses, p.publicBase(m.Host, f)+"/"+m.Project+"/mcp")
	}
	p.render(w, r, http.StatusOK, "scopekey", "Key of "+ns.Scope.Name, "scopes", map[string]any{
		"Scope": ns.Scope, "Key": ns.Key, "Title": title, "Addresses": addresses, "Header": p.scopes.KeyHeader(),
	})
}

// publicBase gives the address that agents use for a host: its mcpBase, or the portal's placeholder.
func (p *Portal) publicBase(host string, f authz.Facts) string {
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
	return "https://<edge>" + f.Prefix
}

func (p *Portal) scopePage(w http.ResponseWriter, r *http.Request) {
	sc, err := p.scopes.Get(r.PathValue("scope"))
	if err != nil {
		p.missing(w, r, http.StatusNotFound, "scopes", "That scope does not exist.")
		return
	}
	p.renderScope(w, r, http.StatusOK, sc, scopeForm{
		Name: sc.Name, Members: sc.Members, Profiles: sc.Profiles, Users: strings.Join(sc.Users, "\n"), OAuthOnly: sc.OAuthOnly,
	})
}

func (p *Portal) renderScope(w http.ResponseWriter, r *http.Request, status int, sc authz.Scope, form scopeForm) {
	members, profiles := p.choices()
	info := p.scopes.Info(sc)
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
	usersText, oauthOnly := r.PostFormValue("users"), r.PostFormValue("oauthOnly") != ""
	users := formUsers(usersText)
	edit := scopeEdit{Members: &members, Profiles: &profiles}
	// A form without the users field changes neither the users nor the sign-in switch.
	if _, ok := r.PostForm["users"]; ok {
		edit.Users, edit.OAuthOnly = &users, &oauthOnly
	}
	if _, err := p.updateScope(r.Context(), user(r.Context()), name, edit); err != nil {
		sc, gerr := p.scopes.Get(name)
		if gerr != nil {
			p.missing(w, r, http.StatusNotFound, "scopes", "That scope does not exist.")
			return
		}
		form := scopeForm{Name: name, Members: members, Profiles: profiles, Users: usersText, OAuthOnly: oauthOnly}
		if errors.Is(err, authz.ErrUsers) {
			form.UsersProblem = problemText(err)
		} else {
			form.Problem = problemText(err)
		}
		p.renderScope(w, r, statusOf(err), sc, form)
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
	ns, err := p.rotateScope(r.Context(), user(r.Context()), name)
	if err != nil {
		p.redirect(w, r, "/scopes", scopeNote(err))
		return
	}
	p.showKey(w, r, ns, "A new key for "+ns.Scope.Name+".")
}

func (p *Portal) removeScopeForm(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("scope")
	if r.PostFormValue("confirm") != name {
		p.redirect(w, r, "/scopes/"+url.PathEscape(name), "name-mismatch")
		return
	}
	note := "scope-removed"
	if err := p.removeScope(r.Context(), user(r.Context()), name); err != nil {
		note = scopeNote(err)
	}
	p.redirect(w, r, "/scopes", note)
}

// scopeNote is the banner after a failed change of a scope's key: the scope is gone, or the change was refused and
// the key still works.
func scopeNote(err error) string {
	if errors.Is(err, authz.ErrNoScope) {
		return "not-found"
	}
	return "refused"
}

// scopeNeeds are the overview's items for the scopes whose check opens fewer profiles than they name.
func (p *Portal) scopeNeeds() []need {
	if p.scopes == nil {
		return nil
	}
	var needs []need
	for _, sc := range p.scopes.All() {
		if _, problem := p.scopes.Grant(sc); problem != "" {
			needs = append(needs, need{
				Tone: "danger", Label: "Scope", Title: "Scope " + sc.Name + " does not open all its profiles",
				Text: problem, Link: "/scopes/" + url.PathEscape(sc.Name), LinkText: "Open scope",
			})
		}
	}
	return needs
}
