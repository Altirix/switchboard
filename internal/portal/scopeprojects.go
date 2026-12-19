package portal

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/Altirix/switchboard/internal/authz"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/names"
)

// This file gives each new project a scope of its own, and takes a removed project out of its scopes
// (docs/design.md, section 12.3). The hub does it for its own projects, and for the projects of a peer that the
// owner adds or removes through the hub.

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

// maxRecorded is the largest answer of a peer to an add or a remove of a project that the hub keeps.
const maxRecorded = 1 << 20

// errRecordedTooLarge is the error of a peer's answer over maxRecorded.
var errRecordedTooLarge = errors.New("the peer's answer is too large")

// recorder keeps a peer's answer, so that the hub can read it before it answers. It keeps at most maxRecorded bytes.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (rec *recorder) Header() http.Header { return rec.header }

func (rec *recorder) Write(b []byte) (int, error) {
	if rec.body.Len()+len(b) > maxRecorded {
		return 0, errRecordedTooLarge
	}
	return rec.body.Write(b)
}

func (rec *recorder) WriteHeader(status int) {
	if rec.status == 0 {
		rec.status = status
	}
}

// replay sends the kept answer on.
func (rec *recorder) replay(w http.ResponseWriter) {
	maps.Copy(w.Header(), rec.header)
	w.WriteHeader(max(rec.status, http.StatusOK))
	_, _ = w.Write(rec.body.Bytes())
}

// projectChange names a request through the hub that adds or removes a project of a peer.
type projectChange struct {
	add, api bool
	// project is the removed project, from the path. An added project's name comes from the peer's answer.
	project string
}

// projectChangeOf finds a request that adds or removes a project of a peer, under /<peer>/.
func projectChangeOf(r *http.Request, peerName string) (projectChange, bool) {
	rest := strings.TrimPrefix(r.URL.Path, "/"+peerName)
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	switch {
	case r.Method == http.MethodPost && rest == "/projects":
		return projectChange{add: true}, true
	case r.Method == http.MethodPost && rest == "/api/v1/projects":
		return projectChange{add: true, api: true}, true
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "projects" && parts[2] == "remove":
		return projectChange{project: parts[1]}, true
	case r.Method == http.MethodDelete && len(parts) == 4 && strings.Join(parts[:3], "/") == "api/v1/projects":
		return projectChange{api: true, project: parts[3]}, true
	}
	return projectChange{}, false
}

// passProjectChange passes a request that adds or removes a project on to its peer. When the peer did it, the hub
// makes the new project's scope and shows its key once, or takes the removed project out of its scopes.
func (p *Portal) passProjectChange(w http.ResponseWriter, r *http.Request, pe *peer, c projectChange) {
	rec := &recorder{header: http.Header{}}
	p.passToPeer(rec, r, pe)
	switch {
	case c.add && c.api && rec.status == http.StatusCreated:
		var created map[string]any
		if json.Unmarshal(rec.body.Bytes(), &created) == nil {
			if name, ok := created["name"].(string); ok && names.Valid(name) {
				ns, problem := p.projectScope(r, pe.name, name)
				created["scope"], created["scopeError"] = ns, problem
				writeJSON(w, http.StatusCreated, created)
				return
			}
		}
	case c.add && rec.status == http.StatusSeeOther:
		if name, ok := createdProject(rec.header.Get("Location"), pe.name); ok {
			if ns, _ := p.projectScope(r, pe.name, name); ns != nil {
				p.showKey(w, r, *ns, "The project "+name+" was added on host "+pe.name+". Its scope has a key.")
				return
			}
		}
	case !c.add && (rec.status == http.StatusNoContent || (rec.status == http.StatusSeeOther && rec.header.Get("Location") == "/"+pe.name+"/projects?msg=removed")):
		p.projectGone(r, pe.name, c.project)
	}
	rec.replay(w)
}

// createdProject gives the project of a peer's redirect after an add: /<peer>/projects/<name>?msg=created.
func createdProject(location, peerName string) (string, bool) {
	u, err := url.Parse(location)
	if err != nil || u.Query().Get("msg") != "created" {
		return "", false
	}
	name, ok := strings.CutPrefix(u.Path, "/"+peerName+"/projects/")
	return name, ok && names.Valid(name)
}
