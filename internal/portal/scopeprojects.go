package portal

import (
	"net/http"

	"github.com/Altirix/switchboard/internal/authz"
	"github.com/Altirix/switchboard/internal/logtext"
)

// This file gives each new project a scope of its own, and takes a removed project out of its scopes
// (docs/design.md, section 12.3). The hub does it for its own projects, and for the projects of a peer that the
// owner adds or removes through the hub (peerapi.go).

// ProjectCreated is the answer to POST /api/v1/projects. On the hub, it holds the new project's scope and key.
type ProjectCreated struct {
	ProjectInfo
	Scope *authz.Issued `json:"scope,omitempty"`
	// ScopeError says why the project has no scope of its own, when the hub could not make it.
	ScopeError string `json:"scopeError,omitempty"`
}

// projectScope makes the scope of a new project, on the hub. It gives nil on a peer.
func (p *Portal) projectScope(r *http.Request, host, project string) (*authz.Issued, string) {
	if p.scopes == nil {
		return nil, ""
	}
	ns, err := p.ownScope(r.Context(), user(r.Context()), host, project)
	if err != nil {
		p.opt.Log.Error("scope of a new project", "host", logtext.Clean(host), "project", logtext.Clean(project), "error", logtext.Clean(err.Error()))
		return nil, err.Error()
	}
	return &ns, ""
}

// projectGone takes a removed project out of its scopes, on the hub.
func (p *Portal) projectGone(r *http.Request, host, project string) {
	if p.scopes != nil {
		p.dropProject(r.Context(), user(r.Context()), host, project, p.opt.Now())
	}
}
