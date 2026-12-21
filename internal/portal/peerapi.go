package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/names"
)

// This file is the hub as a client of a peer's API (docs/design.md, section 12.7). The hub adds and removes a peer's
// project through the peer's API, and acts on the typed answer: it makes the new project's scope, or takes the
// removed project out of its scopes.

// maxPeerAnswer is the largest answer of a peer's API that the hub reads.
const maxPeerAnswer = 1 << 20

// peerError is a peer's refusal: its status and the error that it gave.
type peerError struct {
	status int
	text   string
}

func (e peerError) Error() string { return e.text }

// doPeer calls a peer at an escaped path for user, with the hub's token, and gives the status and the
// answer: at most maxPage bytes for a page as data, else maxPeerAnswer. It sends in as JSON when it is not nil.
func (p *Portal) doPeer(ctx context.Context, pe *peer, token []byte, user, method, path string, in any, page bool) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	// path is escaped already, so it joins the base as it is.
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(pe.base.String(), "/")+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set(HeaderUser, user)
	req.Header.Set(HeaderHub, p.cfg.Host)
	req.Header.Set(HeaderRequest, "1")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if page {
		req.Header.Set(HeaderPage, "data")
	}
	resp, err := p.opt.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	limit := int64(maxPeerAnswer)
	if page {
		limit = maxPage
	}
	raw, err := guard.ReadAll(resp.Body, limit)
	return resp.StatusCode, raw, err
}

// callPeer calls a peer's API for user with the token of the peer's file. See callPeerWith.
func (p *Portal) callPeer(ctx context.Context, pe *peer, user, method, path string, in, out any, want int) error {
	token, err := p.tokenOf(pe)
	if err != nil {
		pe.tokenFailed(err)
		return err
	}
	return p.callPeerWith(ctx, pe, token, user, method, path, in, out, want)
}

// callPeerWith calls a peer's API and reads the answer into out when the status is want. Any other status is a
// peerError, with the error that the peer gave.
func (p *Portal) callPeerWith(ctx context.Context, pe *peer, token []byte, user, method, path string, in, out any, want int) error {
	status, raw, err := p.doPeer(ctx, pe, token, user, method, path, in, false)
	switch {
	case err != nil:
		return err
	case status != want:
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("host %s answered HTTP %d", pe.name, status)
		}
		return peerError{status: status, text: e.Error}
	case out != nil:
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("the answer of host %s is not valid: %w", pe.name, err)
		}
	}
	return nil
}

// peerPage reads a page of a peer as data.
func (p *Portal) peerPage(r *http.Request, pe *peer, path string) (pageData, any, error) {
	token, err := p.tokenOf(pe)
	if err != nil {
		return pageData{}, nil, err
	}
	status, raw, err := p.doPeer(r.Context(), pe, token, user(r.Context()), http.MethodGet, path, nil, true)
	if err != nil {
		return pageData{}, nil, err
	}
	if status != http.StatusOK {
		return pageData{}, nil, fmt.Errorf("host %s answered HTTP %d", pe.name, status)
	}
	return decodePage(raw)
}

// peerStatus gives the status to answer for an error of a call to a peer: the peer's refusal, the hub's own check,
// or else 502.
func peerStatus(err error) int {
	if pe := (peerError{}); errors.As(err, &pe) {
		if pe.status >= 400 && pe.status < 500 {
			return pe.status
		}
		return http.StatusBadGateway
	}
	if status := statusOf(err); status < 500 {
		return status
	}
	return http.StatusBadGateway
}

// peerRoutes are the requests under a peer that the hub answers as the peer's client.
func (p *Portal) peerRoutes() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("POST /{peer}/api/v1/projects", p.peerAddAPI)
	m.HandleFunc("POST /{peer}/projects", p.peerAddForm)
	m.HandleFunc("DELETE /{peer}/api/v1/projects/{project}", p.peerRemoveAPI)
	m.HandleFunc("POST /{peer}/projects/{project}/remove", p.peerRemoveForm)
	return m
}

// addPeerProject adds a project on a peer, then makes its scope.
func (p *Portal) addPeerProject(r *http.Request, pe *peer, pr gateway.Project) (ProjectCreated, error) {
	var created ProjectCreated
	err := p.callPeer(r.Context(), pe, user(r.Context()), http.MethodPost, "/api/v1/projects", pr, &created, http.StatusCreated)
	if err != nil {
		return ProjectCreated{}, err
	}
	if !names.Valid(created.Name) {
		return ProjectCreated{}, fmt.Errorf("host %s gave a project name that is not valid", pe.name)
	}
	created.Scope, created.ScopeError = p.projectScope(r, pe.name, created.Name)
	return created, nil
}

func (p *Portal) peerAddAPI(w http.ResponseWriter, r *http.Request) {
	pe := p.peers()[r.PathValue("peer")]
	var pr gateway.Project
	if err := decodeJSON(w, r, "project", &pr); err != nil {
		apiError(w, err)
		return
	}
	created, err := p.addPeerProject(r, pe, pr)
	if err != nil {
		writeJSON(w, peerStatus(err), map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (p *Portal) peerAddForm(w http.ResponseWriter, r *http.Request) {
	pe := p.peers()[r.PathValue("peer")]
	pr, err := projectForm(r)
	var created ProjectCreated
	if err == nil {
		created, err = p.addPeerProject(r, pe, pr)
	}
	switch {
	case err != nil:
		p.peerNewProject(w, r, pe, err, pr, r.PostFormValue("memoryMax"))
	case created.Scope != nil:
		p.showKey(w, r, *created.Scope, "The project "+created.Name+" was added on host "+pe.name+". Its scope has a key.")
	default:
		p.redirect(w, r, "/"+pe.name+"/projects/"+url.PathEscape(created.Name), "created")
	}
}

// peerNewProject shows a peer's new project form again, with the typed project and why it was refused.
func (p *Portal) peerNewProject(w http.ResponseWriter, r *http.Request, pe *peer, cause error, pr gateway.Project, mem string) {
	pd, data, err := p.peerPage(r, pe, "/"+pe.name+"/projects/new")
	form, ok := data.(*newProjectPage)
	if err != nil || !ok {
		p.render(w, r, peerStatus(cause), "notfound", "Refused", "projects", "Host "+pe.name+" refused the project: "+problemText(cause))
		return
	}
	form.P, form.Mem, form.Problem = pr, mem, problemText(cause)
	pd.Status = peerStatus(cause)
	page, err := p.pageHTML(r, pe, pd, *form)
	if err != nil {
		p.peerDown(w, r, pe, err)
		return
	}
	p.secure(w.Header())
	w.Header().Set("Content-Security-Policy", pageCSP(p.peerFrames(pe)))
	writePage(w, pd.Status, page)
}

// removePeerProject removes a project of a peer, then takes it out of its scopes.
func (p *Portal) removePeerProject(r *http.Request, pe *peer, name string) error {
	err := p.callPeer(r.Context(), pe, user(r.Context()), http.MethodDelete, "/api/v1/projects/"+url.PathEscape(name), nil, nil, http.StatusNoContent)
	if err == nil {
		p.projectGone(r, pe.name, name)
	} else {
		p.opt.Log.Warn("portal hub: a project of a peer was not removed", "host", logtext.Clean(pe.name), "project", logtext.Clean(name), "error", logtext.Clean(err.Error()))
	}
	return err
}

func (p *Portal) peerRemoveAPI(w http.ResponseWriter, r *http.Request) {
	pe := p.peers()[r.PathValue("peer")]
	if err := p.removePeerProject(r, pe, r.PathValue("project")); err != nil {
		writeJSON(w, peerStatus(err), map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (p *Portal) peerRemoveForm(w http.ResponseWriter, r *http.Request) {
	pe, name := p.peers()[r.PathValue("peer")], r.PathValue("project")
	here := "/" + pe.name + "/projects/" + url.PathEscape(name)
	switch {
	case r.PostFormValue("confirm") != name:
		p.redirect(w, r, here, "name-mismatch")
	case p.removePeerProject(r, pe, name) != nil:
		p.redirect(w, r, here, "refused")
	default:
		p.redirect(w, r, "/"+pe.name+"/projects", "removed")
	}
}
