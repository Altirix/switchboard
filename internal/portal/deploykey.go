package portal

import (
	"net/http"
	"net/url"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the deploy key panel of a project's page and its access check (docs/portal.md, PF13). The relay
// makes the key and checks it. The portal shows the public key and asks for checks through the gateway's events.

// keyRoutes are the deploy key endpoints.
func (p *Portal) keyRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/projects/{project}/deploy-key", p.apiDeployKey)
	m.HandleFunc("POST /api/v1/projects/{project}/access-check", p.apiAccessCheck)
	m.HandleFunc("POST "+h+"/projects/{project}/access-check", p.accessCheckForm)
}

// relayProject gives the stored name of a project whose kind uses the relay.
func (p *Portal) relayProject(name string) (string, error) {
	pr, err := p.project(name)
	if err != nil {
		return "", err
	}
	if !p.relayKinds[pr.Kind] {
		return "", errNoKey
	}
	return pr.Name, nil
}

func (p *Portal) apiDeployKey(w http.ResponseWriter, r *http.Request) {
	name, err := p.relayProject(r.PathValue("project"))
	if err != nil {
		apiError(w, err)
		return
	}
	k, err := p.srv.DeployKey(name)
	answer(w, http.StatusOK, k, err)
}

// accessCheck asks the relay to check a project's deploy key. The request is in the audit.
func (p *Portal) accessCheck(r *http.Request, project string) (gateway.DeployKey, error) {
	name, err := p.relayProject(project)
	if err != nil {
		return gateway.DeployKey{}, err
	}
	k, err := p.srv.RequestAccessCheck(name)
	return k, p.record(r, gateway.AuditEntry{Project: name, Action: "project.access_check"}, "refused", err)
}

func (p *Portal) apiAccessCheck(w http.ResponseWriter, r *http.Request) {
	k, err := p.accessCheck(r, r.PathValue("project"))
	answer(w, http.StatusAccepted, k, err)
}

func (p *Portal) accessCheckForm(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("project")
	here := p.link("/projects/" + url.PathEscape(name))
	if _, err := p.accessCheck(r, name); err != nil {
		p.redirect(w, r, here, "refused")
		return
	}
	p.redirect(w, r, here, "access-check")
}

// keyData adds the deploy key panel's data to a project page, when the project's kind uses the relay.
func (p *Portal) keyData(pr gateway.Project, data map[string]any) {
	if !p.relayKinds[pr.Kind] {
		return
	}
	k, err := p.srv.DeployKey(pr.Name)
	if err != nil {
		return
	}
	data["Key"] = k
	if path := githubPath(pr.Repo); path != "" {
		data["KeysPage"] = "https://github.com/" + path + "/settings/keys/new"
	}
}
