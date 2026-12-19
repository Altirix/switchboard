package portal

import (
	"context"
	"net/http"
	"net/url"

	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	"github.com/Altirix/switchboard/internal/gateway"
)

// changeRoutes are the change request endpoints and page (docs/portal.md, section 6g).
func (p *Portal) changeRoutes(m *http.ServeMux, host string) {
	if p.opt.Changes == nil {
		return
	}
	m.HandleFunc("GET /api/v1/projects/{project}/changes", p.apiChanges)
	m.HandleFunc("POST /api/v1/projects/{project}/changes/{id}", jsonAPI("change", http.StatusOK, p.apiResolve))
	m.HandleFunc("GET "+host+"/changes", p.changesPage)
	m.HandleFunc("POST "+host+"/changes/resolve", p.resolveForm)
}

// sharedProject refuses a project whose kind does not have the shared capability. It gives the stored name, so a
// file path never holds the name from the request.
func (p *Portal) sharedProject(name string) (string, error) {
	pr, err := p.project(name)
	if err == nil && !p.hasCapability(pr.Kind, sharedcap.Name) {
		err = errNoProject
	}
	return pr.Name, err
}

func (p *Portal) changesOf(ctx context.Context, name string) ([]sharedcap.Change, error) {
	project, err := p.sharedProject(name)
	if err != nil {
		return nil, err
	}
	return p.opt.Changes.Changes(ctx, project)
}

func (p *Portal) apiChanges(w http.ResponseWriter, r *http.Request) {
	list, err := p.changesOf(r.Context(), r.PathValue("project"))
	answer(w, http.StatusOK, list, err)
}

// resolveChange resolves a change as the owner, audits it, and tells the session that asked.
func (p *Portal) resolveChange(r *http.Request, name, id, status, note string) (sharedcap.Change, error) {
	project, err := p.sharedProject(name)
	if err != nil {
		return sharedcap.Change{}, err
	}
	ch, err := p.opt.Changes.Resolve(r.Context(), project, id, status, note, "owner:"+user(r.Context()))
	err = p.record(r, gateway.AuditEntry{Project: project, Action: "change.resolve", Target: id, Detail: status}, "refused", err)
	if err != nil {
		return ch, badRequestUnless(err, sharedcap.ErrNoChange)
	}
	p.srv.Emit(gateway.Event{Type: sharedcap.EventChangeResolved, Project: project, Detail: ch.ID + " " + ch.Status})
	p.srv.NotifySession(project, ch.From, sharedcap.ResolvedNotice(ch))
	return ch, nil
}

// resolution is the body of a change's resolution.
type resolution struct {
	Status string `json:"status"`
	Note   string `json:"note"`
}

func (p *Portal) apiResolve(r *http.Request, body resolution) (any, error) {
	return p.resolveChange(r, r.PathValue("project"), r.PathValue("id"), body.Status, body.Note)
}

// changesPage is the data of the Changes page: the projects with shared units, the one it shows, and its change
// requests.
type changesPage struct {
	Projects []gateway.Project
	Project  string
	Changes  []sharedcap.Change
}

func (p *Portal) changesPage(w http.ResponseWriter, r *http.Request) {
	projects, project := p.pickProject(r, func(kind string) bool { return p.hasCapability(kind, sharedcap.Name) })
	data := changesPage{Projects: projects, Project: project}
	if project != "" {
		list, err := p.changesOf(r.Context(), project)
		if err != nil {
			p.render(w, r, statusOf(err), "notfound", "Not found", "changes", "That project does not exist, or has no shared units.")
			return
		}
		data.Changes = list
	}
	p.render(w, r, http.StatusOK, "changes", "Changes", "changes", data)
}

func (p *Portal) resolveForm(w http.ResponseWriter, r *http.Request) {
	project := r.PostFormValue("project")
	back := p.link("/changes?project=" + url.QueryEscape(project))
	switch _, err := p.resolveChange(r, project, r.PostFormValue("id"), r.PostFormValue("status"), r.PostFormValue("note")); {
	case err == nil:
		p.redirect(w, r, back, "change-resolved")
	case statusOf(err) == http.StatusNotFound:
		p.redirect(w, r, back, "not-found")
	default:
		p.redirect(w, r, back, "refused")
	}
}
