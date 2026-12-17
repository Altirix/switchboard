package portal

import (
	"cmp"
	"net/http"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the drain before a reset, of the whole host or of one project (docs/portal.md, flow 7d).

// drainView is what the drain page and the drain API show.
type drainView struct {
	gateway.DrainStatus
	// Project is the project that drains, or empty when the whole host drains.
	Project string `json:"project,omitempty"`
	// Sessions are the live and parked sessions that the drain ends.
	Sessions []gateway.SessionInfo `json:"sessions"`
	// Safe is true when it drains and no session is live or parked: the host or project can reset.
	Safe bool `json:"safe"`
}

// Target is the name to type to confirm: the project, or the host.
func (d drainView) Target(host string) string {
	if d.Project != "" {
		return d.Project
	}
	return host
}

func (p *Portal) drainView(project string) drainView {
	st := p.srv.Drained(project)
	return drainView{DrainStatus: st, Project: project, Sessions: p.srv.Sessions(project), Safe: st.Safe()}
}

// drainTarget gives the stored name of the project in the request path, or empty for the host. Only a known project
// passes, so no request value reaches the server.
func (p *Portal) drainTarget(r *http.Request) (string, error) {
	name := r.PathValue("project")
	if name == "" {
		return "", nil
	}
	pr, err := p.project(name)
	return pr.Name, err
}

// drain starts or stops a drain of the host (empty project) or of one project, and audits it.
func (p *Portal) drain(r *http.Request, project string, on bool) error {
	entry := gateway.AuditEntry{Action: "drain", Project: project, Target: cmp.Or(project, p.cfg.Host)}
	if on {
		if err := p.srv.Drain(project); err != nil {
			return err
		}
	} else {
		p.srv.Resume(project)
		entry.Action = "drain.resume"
	}
	p.audit(r, entry)
	return nil
}

func (p *Portal) apiDrainStatus(w http.ResponseWriter, r *http.Request) {
	project, err := p.drainTarget(r)
	answer(w, http.StatusOK, p.drainView(project), err)
}

func (p *Portal) apiDrain(w http.ResponseWriter, r *http.Request)  { p.apiDrainDo(w, r, true) }
func (p *Portal) apiResume(w http.ResponseWriter, r *http.Request) { p.apiDrainDo(w, r, false) }

func (p *Portal) apiDrainDo(w http.ResponseWriter, r *http.Request, on bool) {
	project, err := p.drainTarget(r)
	if err == nil {
		err = p.drain(r, project, on)
	}
	status := http.StatusOK
	if on {
		status = http.StatusAccepted
	}
	answer(w, status, p.drainView(project), err)
}

func (p *Portal) drainPage(w http.ResponseWriter, r *http.Request) {
	project, err := p.drainTarget(r)
	if err != nil {
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "projects", "That project does not exist.")
		return
	}
	title := "Drain"
	if project != "" {
		title = "Drain " + project
	}
	p.render(w, r, http.StatusOK, "drain", title, "projects", p.drainView(project))
}

// drainForm starts a drain when the owner typed the name of the host or project, or resumes.
func (p *Portal) drainForm(w http.ResponseWriter, r *http.Request) {
	project, err := p.drainTarget(r)
	if err != nil {
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "projects", "That project does not exist.")
		return
	}
	back := p.link("/drain")
	if project != "" {
		back = p.link("/projects/" + project + "/drain")
	}
	resume := r.PostFormValue("action") == "resume"
	if !resume && r.PostFormValue("confirm") != cmp.Or(project, p.cfg.Host) {
		p.redirect(w, r, back, "name-mismatch")
		return
	}
	// The project was found above, so the drain cannot fail unless it was removed since. The page then shows it.
	_ = p.drain(r, project, !resume)
	note := map[bool]string{true: "resumed", false: "draining"}[resume]
	if project != "" {
		note = "project-" + note
	}
	p.redirect(w, r, back, note)
}

func (p *Portal) drainRoutes(m *http.ServeMux, h string) {
	for _, scope := range []string{"", "/projects/{project}"} {
		m.HandleFunc("GET /api/v1"+scope+"/drain", p.apiDrainStatus)
		m.HandleFunc("POST /api/v1"+scope+"/drain", p.apiDrain)
		m.HandleFunc("DELETE /api/v1"+scope+"/drain", p.apiResume)
		m.HandleFunc("GET "+h+scope+"/drain", p.drainPage)
		m.HandleFunc("POST "+h+scope+"/drain", p.drainForm)
	}
}
