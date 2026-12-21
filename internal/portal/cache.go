package portal

import (
	"fmt"
	"net/http"

	"github.com/Altirix/switchboard/internal/build"
	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	"github.com/Altirix/switchboard/internal/gateway"

	"github.com/Altirix/switchboard/internal/logtext"
)

// cacheRoutes are the cache endpoints (docs/portal.md, section 8).
func (p *Portal) cacheRoutes(m *http.ServeMux) {
	if p.opt.Cache == nil {
		return
	}
	m.HandleFunc("GET /api/v1/projects/{project}/samples/{name}/cache", p.apiCache)
	m.HandleFunc("POST /api/v1/projects/{project}/samples/{name}/cache", p.apiCache)
	m.HandleFunc("DELETE /api/v1/projects/{project}/samples/{name}/cache", p.apiCache)
}

// cacheProject gives a project whose kind has the store and the cache.
func (p *Portal) cacheProject(name string) (gateway.Project, error) {
	name, err := p.storeProject(name)
	if err != nil {
		return gateway.Project{}, err
	}
	pr, err := p.project(name)
	if err == nil && (p.opt.Cache == nil || p.caches[pr.Kind] == nil) {
		err = fmt.Errorf("%w with a cache: the kind %s has none", errNoProject, pr.Kind)
	}
	return pr, err
}

// cacheDo looks up (GET), builds (POST) or purges (DELETE) the cache of a sample. A build or a purge is in the audit.
func (p *Portal) cacheDo(r *http.Request, method, project, name string) (cachecap.Entry, error) {
	pr, err := p.cacheProject(project)
	if err != nil {
		return cachecap.Entry{}, err
	}
	m := p.opt.Cache
	switch method {
	case http.MethodPost:
		e, err := m.Build(pr, name, p.srv.BuildRunner())
		return e, p.record(r, gateway.AuditEntry{Project: project, Action: "sample.cache.build", Target: name}, "refused", err)
	case http.MethodDelete:
		err := p.record(r, gateway.AuditEntry{Project: project, Action: "sample.cache.purge", Target: name}, "refused", m.Purge(pr, name))
		if err != nil {
			return cachecap.Entry{}, err
		}
	}
	return m.Entry(pr, name)
}

func (p *Portal) apiCache(w http.ResponseWriter, r *http.Request) {
	e, err := p.cacheDo(r, r.Method, r.PathValue("project"), r.PathValue("name"))
	status := http.StatusOK
	if r.Method == http.MethodPost {
		status = http.StatusAccepted
	}
	answer(w, status, e, err)
}

// buildOnUpload starts the build of a new sample's cache, when its kind asks for it.
func (p *Portal) buildOnUpload(project, name string) {
	pr, err := p.cacheProject(project)
	if err != nil || !p.caches[pr.Kind].OnUpload {
		return
	}
	if _, err := p.opt.Cache.Build(pr, name, p.srv.BuildRunner()); err != nil {
		p.opt.Log.Error("cache build on upload", "project", pr.Name, "sample", logtext.Clean(name), "error", logtext.Clean(err.Error()))
	}
}

// cacheEntry is the cache of a sample for its page, or nil when the project has no cache.
func (p *Portal) cacheEntry(project, name string) *cachecap.Entry {
	pr, err := p.cacheProject(project)
	if err != nil {
		return nil
	}
	e, err := p.opt.Cache.Entry(pr, name)
	if err != nil {
		e = cachecap.Entry{Sample: name, State: build.StateFailed, Error: err.Error()}
	}
	return &e
}
