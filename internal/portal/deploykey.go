package portal

import (
	"context"
	"net/http"
	"net/url"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the deploy key panel of a project's page and its access check (docs/portal.md, PF13). The relay
// makes the key and checks it. The portal shows the public key and asks for checks through the relay capability's book.

// keyRoutes are the deploy key endpoints.
func (p *Portal) keyRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/projects/{project}/deploy-key", p.apiDeployKey)
	m.HandleFunc("POST /api/v1/projects/{project}/access-check", p.apiAskKey(accessCheck))
	m.HandleFunc("POST "+h+"/projects/{project}/access-check", p.askKeyForm(accessCheck))
	m.HandleFunc("POST /api/v1/projects/{project}/deploy-key/rotate", p.apiAskKey(keyRotation))
	m.HandleFunc("POST "+h+"/projects/{project}/deploy-key/rotate", p.askKeyForm(keyRotation))
}

// relayProject gives a project whose kind uses the relay.
func (p *Portal) relayProject(name string) (gateway.Project, error) {
	pr, err := p.project(name)
	if err == nil && !p.usesRelay(pr.Kind) {
		err = errNoKey
	}
	return pr, err
}

func (p *Portal) apiDeployKey(w http.ResponseWriter, r *http.Request) {
	pr, err := p.relayProject(r.PathValue("project"))
	if err != nil {
		apiError(w, err)
		return
	}
	k, err := p.opt.Relay.DeployKey(r.Context(), pr)
	answer(w, http.StatusOK, k, err)
}

// keyAsk is a request to the relay about a deploy key: its action in the audit, the banner of the page after it, and
// whether the owner types the project's name first.
type keyAsk struct {
	action, done string
	confirm      bool
	ask          func(*relaycap.Book, context.Context, gateway.Project) (relaycap.DeployKey, error)
}

// accessCheck asks the relay to check the key. keyRotation asks it to delete the key and make a new one. The old key
// stops working at once, and the relay cannot reach the remote until the owner puts the new key on the git host.
var (
	accessCheck = keyAsk{action: "project.access_check", done: "access-check", ask: (*relaycap.Book).RequestAccessCheck}
	keyRotation = keyAsk{action: "project.key_rotation", done: "key-rotation", confirm: true, ask: (*relaycap.Book).RequestKeyRotation}
)

// askKey sends a request to the relay. The request is in the audit.
func (p *Portal) askKey(r *http.Request, a keyAsk) (relaycap.DeployKey, error) {
	pr, err := p.relayProject(r.PathValue("project"))
	if err != nil {
		return relaycap.DeployKey{}, err
	}
	k, err := a.ask(p.opt.Relay, r.Context(), pr)
	return k, p.record(r, gateway.AuditEntry{Project: pr.Name, Action: a.action}, "refused", err)
}

func (p *Portal) apiAskKey(a keyAsk) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		k, err := p.askKey(r, a)
		answer(w, http.StatusAccepted, k, err)
	}
}

func (p *Portal) askKeyForm(a keyAsk) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name, note := r.PathValue("project"), a.done
		if a.confirm && r.PostFormValue("confirm") != name {
			note = "name-mismatch"
		} else if _, err := p.askKey(r, a); err != nil {
			note = "refused"
		}
		p.redirect(w, r, p.link("/projects/"+url.PathEscape(name)), note)
	}
}

// keyData adds the deploy key panel's data to a project page, when the project's kind uses the relay. A key that
// cannot be read, and a relay that does not call, show as problems in the panel.
func (p *Portal) keyData(ctx context.Context, pr gateway.Project, data *projectPage) {
	if !p.usesRelay(pr.Kind) {
		return
	}
	if c := p.srv.CheckRelay(); !c.OK {
		data.RelayProblem = c.Reason
	}
	k, err := p.opt.Relay.DeployKey(ctx, pr)
	if err != nil {
		p.opt.Log.Warn("cannot read a deploy key", "project", pr.Name, "error", err.Error())
		data.KeyProblem = "The gateway's log has the reason."
		return
	}
	data.Key = &k
	if path := githubPath(pr.Repo); path != "" {
		data.KeysPage = "https://github.com/" + path + "/settings/keys/new"
	}
}
