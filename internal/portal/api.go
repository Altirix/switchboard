package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/render"
	"github.com/Altirix/switchboard/internal/store"
)

func (p *Portal) routes() {
	m := http.NewServeMux()
	h := "/" + p.cfg.Host

	m.HandleFunc("GET /api/v1/projects", p.apiProjects)
	m.HandleFunc("POST /api/v1/projects", p.apiAddProject)
	m.HandleFunc("DELETE /api/v1/projects/{project}", p.apiRemoveProject)
	m.HandleFunc("GET /api/v1/projects/{project}/sessions", p.apiSessions)
	m.HandleFunc("GET /api/v1/sessions", p.apiSessions)
	m.HandleFunc("GET /api/v1/sessions/{id}", p.apiSession)
	m.HandleFunc("POST /api/v1/sessions/{id}/end", p.apiEnd)
	m.HandleFunc("POST /api/v1/sessions/{id}/restart", p.apiRestart)
	m.HandleFunc("DELETE /api/v1/sessions/{id}", p.apiDiscard)
	m.HandleFunc("GET /api/v1/kinds", p.apiKinds)
	m.HandleFunc("GET /api/v1/audit", p.apiAudit)
	m.HandleFunc("GET /api/v1/events", p.apiEvents)
	m.HandleFunc("GET /api/v1/version", p.apiVersion)
	m.HandleFunc("GET /api/v1/host", p.apiHost)
	if len(p.peers) > 0 {
		m.HandleFunc("GET /hosts", p.hostsPage)
	}
	if p.cfg.Endpoints != nil {
		m.HandleFunc("GET /api/v1/endpoints", p.apiEndpoints)
		m.HandleFunc("GET /endpoints", p.endpointsPage)
	}
	m.HandleFunc("GET /api/v1/drain", p.apiDrainStatus)
	m.HandleFunc("POST /api/v1/drain", p.apiDrain)
	m.HandleFunc("DELETE /api/v1/drain", p.apiResume)
	m.HandleFunc("GET /api/v1/projects/{project}/drain", p.apiDrainStatus)
	m.HandleFunc("POST /api/v1/projects/{project}/drain", p.apiDrain)
	m.HandleFunc("DELETE /api/v1/projects/{project}/drain", p.apiResume)
	if len(p.stores) > 0 {
		m.HandleFunc("GET /api/v1/projects/{project}/samples", p.apiSamples)
		m.HandleFunc("PUT /api/v1/projects/{project}/samples/{name}", p.apiUpload)
		m.HandleFunc("PATCH /api/v1/projects/{project}/samples/{name}", p.apiUpdateSample)
		m.HandleFunc("DELETE /api/v1/projects/{project}/samples/{name}", p.apiDeleteSample)
		m.HandleFunc("POST /api/v1/projects/{project}/samples/{name}/verify", p.apiVerify)
		m.HandleFunc("GET /api/v1/projects/{project}/samples/{name}/content", p.download)
	}
	p.cacheRoutes(m)
	p.changeRoutes(m, h)
	m.HandleFunc("GET /api/v1/projects/{project}/branches", p.apiBranches)
	m.HandleFunc("GET "+h+"/branches", p.branchesPage)
	m.HandleFunc("GET /api/v1/projects/{project}/evidence", p.apiEvidence)
	m.HandleFunc("GET /api/v1/projects/{project}/evidence/file", p.evidenceDownload)
	m.HandleFunc("GET "+h+"/evidence", p.evidencePage)
	m.HandleFunc("GET /api/v1/resources", p.apiResources)
	m.HandleFunc("GET "+h+"/resources", p.resourcesPage)

	if p.opt.Units != nil {
		m.HandleFunc("GET /api/v1/projects/{project}/units", p.apiUnits)
		m.HandleFunc("DELETE /api/v1/projects/{project}/claims/{unit...}", p.apiBreak)
		m.HandleFunc("POST /api/v1/sessions/{id}/lead", p.apiLead)
		m.HandleFunc("DELETE /api/v1/sessions/{id}/lead", p.apiUnlead)
		m.HandleFunc("GET "+h+"/units", p.unitsPage)
		m.HandleFunc("DELETE /api/v1/projects/{project}/ready/{unit...}", p.apiClearReady)
		m.HandleFunc("POST "+h+"/units/{action}", p.breakForm)
		p.recordRoutes(m)
	}
	m.HandleFunc("GET /static/{file}", p.static)
	m.HandleFunc("GET /{$}", p.overview)
	m.HandleFunc("GET /sessions", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, h+"/sessions?"+r.URL.RawQuery, http.StatusSeeOther) //nolint:gosec // The path is the portal's own; only the query is the client's.
	})
	m.HandleFunc("GET "+h+"/{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusSeeOther) })
	m.HandleFunc("GET "+h+"/sessions", p.sessionsPage)
	m.HandleFunc("GET "+h+"/sessions/{id}", p.sessionPage)
	m.HandleFunc("POST "+h+"/sessions/{id}/{action}", p.sessionAction)
	m.HandleFunc("GET "+h+"/projects", p.projectsPage)
	m.HandleFunc("GET "+h+"/projects/new", p.newProjectPage)
	m.HandleFunc("POST "+h+"/projects", p.createProject)
	m.HandleFunc("GET "+h+"/projects/{project}", p.projectPage)
	m.HandleFunc("POST "+h+"/projects/{project}/remove", p.removeProject)
	if p.views {
		m.HandleFunc("GET "+h+"/views", p.viewsPage)
		m.HandleFunc("GET "+h+"/views/{kind}", p.viewPage)
		p.renderRoutes(m, h)
	}
	p.keyRoutes(m, h)
	m.HandleFunc("GET "+h+"/drain", p.drainPage)
	m.HandleFunc("POST "+h+"/drain", p.drainForm)
	m.HandleFunc("GET "+h+"/projects/{project}/drain", p.drainPage)
	m.HandleFunc("POST "+h+"/projects/{project}/drain", p.drainForm)
	m.HandleFunc("GET "+h+"/kinds", p.kindsPage)
	m.HandleFunc("GET "+h+"/audit", p.auditPage)
	if len(p.stores) > 0 {
		m.HandleFunc("GET "+h+"/samples", p.samplesPage)
		m.HandleFunc("POST "+h+"/samples", p.uploadForm)
		m.HandleFunc("GET "+h+"/samples/{sha}", p.samplePage)
		m.HandleFunc("POST "+h+"/samples/{sha}/{action}", p.sampleAction)
	}
	m.HandleFunc("/", p.notFound)
	p.mux = m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// answer writes the error when err is not nil. Else it writes v as JSON, or only the status when v is nil.
func answer(w http.ResponseWriter, status int, v any, err error) {
	switch {
	case err != nil:
		apiError(w, err)
	case v == nil:
		w.WriteHeader(status)
	default:
		writeJSON(w, status, v)
	}
}

// decodeJSON reads a small JSON body with known fields only into v.
func decodeJSON(w http.ResponseWriter, r *http.Request, what string, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return badRequest("%s: %s", what, err.Error())
	}
	return nil
}

// orEmpty gives an empty slice for nil, so that JSON shows [] and not null.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// apiError writes {"error": ...} with the status that fits err.
func apiError(w http.ResponseWriter, err error) {
	writeJSON(w, statusOf(err), map[string]string{"error": err.Error()})
}

func statusOf(err error) int {
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, gateway.ErrNoSession), errors.Is(err, store.ErrNotFound), errors.Is(err, errNoProject),
		errors.Is(err, unitscap.ErrNotHeld), errors.Is(err, sharedcap.ErrNoChange), errors.Is(err, recordscap.ErrNoConflict), errors.Is(err, render.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, gateway.ErrProjectExists), errors.Is(err, gateway.ErrProjectBusy), errors.Is(err, store.ErrExists),
		errors.Is(err, cachecap.ErrBuilding):
		return http.StatusConflict
	case errors.Is(err, store.ErrTooLarge), errors.Is(err, store.ErrQuota), errors.As(err, &mbe):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errNoDownload):
		return http.StatusForbidden
	case errors.Is(err, store.ErrName), errors.Is(err, store.ErrBadTags), errors.Is(err, store.ErrNotesSize), errors.Is(err, errBadRequest):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

var (
	errNoProject  = errors.New("no such project")
	errNoKey      = fmt.Errorf("%w with a deploy key: its kind does not use the relay", errNoProject)
	errBadRequest = errors.New("bad request")
)

func badRequest(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errBadRequest, fmt.Sprintf(format, a...))
}

// ProjectInfo is a project as the API gives it.
type ProjectInfo struct {
	gateway.Project
	Live       int    `json:"live"`
	MCPAddress string `json:"mcpAddress"`
}

func (p *Portal) project(name string) (gateway.Project, error) {
	for _, pr := range p.srv.Projects() {
		if pr.Name == name {
			return pr, nil
		}
	}
	return gateway.Project{}, errNoProject
}

func (p *Portal) apiProjects(w http.ResponseWriter, _ *http.Request) {
	projects := p.srv.Projects()
	out := make([]ProjectInfo, 0, len(projects))
	for _, pr := range projects {
		out = append(out, ProjectInfo{Project: pr, Live: p.srv.Live(pr.Name), MCPAddress: p.mcpAddress(pr.Name)})
	}
	writeJSON(w, http.StatusOK, out)
}

// badRequestUnless marks err as a bad request, unless it is the error keep.
func badRequestUnless(err, keep error) error {
	if err == nil || errors.Is(err, keep) {
		return err
	}
	return badRequest("%s", err.Error())
}

func (p *Portal) addProject(r *http.Request, pr gateway.Project) (gateway.Project, error) {
	added, err := p.srv.AddProject(pr)
	err = p.record(r, gateway.AuditEntry{Project: pr.Name, Action: "project.create", Target: pr.Kind}, "refused", err)
	return added, badRequestUnless(err, gateway.ErrProjectExists)
}

func (p *Portal) apiAddProject(w http.ResponseWriter, r *http.Request) {
	var pr gateway.Project
	if err := decodeJSON(w, r, "project", &pr); err != nil {
		apiError(w, err)
		return
	}
	added, err := p.addProject(r, pr)
	answer(w, http.StatusCreated, ProjectInfo{Project: added, MCPAddress: p.mcpAddress(added.Name)}, err)
}

// removeProjectNamed removes a project, then its samples, so that a new project with the same name starts empty.
func (p *Portal) removeProjectNamed(r *http.Request, name string) error {
	err := p.srv.RemoveProject(name)
	if err == nil {
		err = p.store.RemoveProject(name)
	}
	err = p.record(r, gateway.AuditEntry{Project: name, Action: "project.remove"}, "refused", err)
	return badRequestUnless(err, gateway.ErrProjectBusy)
}

func (p *Portal) apiRemoveProject(w http.ResponseWriter, r *http.Request) {
	answer(w, http.StatusNoContent, nil, p.removeProjectNamed(r, r.PathValue("project")))
}

func (p *Portal) apiSessions(w http.ResponseWriter, r *http.Request) {
	project := cmp.Or(r.PathValue("project"), r.URL.Query().Get("project"))
	writeJSON(w, http.StatusOK, orEmpty(p.srv.Sessions(project)))
}

func (p *Portal) apiSession(w http.ResponseWriter, r *http.Request) {
	s, err := p.srv.SessionByID(r.PathValue("id"))
	answer(w, http.StatusOK, s, err)
}

// sessionDo runs one action on a session and audits it.
func (p *Portal) sessionDo(r *http.Request, id, action string) error {
	s, err := p.srv.SessionByID(id)
	if err != nil {
		return err
	}
	switch action {
	case "end":
		err = p.srv.EndSession(id, "ended in the portal by "+user(r.Context()))
	case "restart":
		err = p.srv.RestartSession(id)
	case "discard":
		if s.State != gateway.StateParked {
			return badRequest("only a parked session can be discarded; end it first")
		}
		err = p.srv.DiscardParked(id)
	case "lead", "unlead":
		err = p.setLead(s, action == "lead")
	default:
		return badRequest("no action %q", action)
	}
	return p.record(r, gateway.AuditEntry{Project: s.Project, Session: id, Action: "session." + action, Target: s.Branch()}, "failed", err)
}

func (p *Portal) apiEnd(w http.ResponseWriter, r *http.Request)     { p.apiSessionDo(w, r, "end") }
func (p *Portal) apiRestart(w http.ResponseWriter, r *http.Request) { p.apiSessionDo(w, r, "restart") }

func (p *Portal) apiDiscard(w http.ResponseWriter, r *http.Request) { p.apiSessionDo(w, r, "discard") }

func (p *Portal) apiSessionDo(w http.ResponseWriter, r *http.Request, action string) {
	answer(w, http.StatusAccepted, nil, p.sessionDo(r, r.PathValue("id"), action))
}

func (p *Portal) apiKinds(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.srv.Kinds())
}

func auditFilter(r *http.Request) func(gateway.AuditEntry) bool {
	q := r.URL.Query()
	project, actor, action := q.Get("project"), q.Get("actor"), q.Get("action")
	return func(e gateway.AuditEntry) bool {
		return (project == "" || e.Project == project) && (actor == "" || e.Actor == actor) && (action == "" || e.Action == action)
	}
}

func (p *Portal) apiAudit(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 || n > 1000 {
		n = 100
	}
	writeJSON(w, http.StatusOK, orEmpty(p.srv.AuditTail(n, auditFilter(r))))
}

// apiEvents streams the gateway's events as server-sent events (docs/portal.md, PD03). The pages reload their
// content when one comes.
func (p *Portal) apiEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "retry: 3000\n\n")
	flusher.Flush()
	last := p.srv.LastEvent()
	for {
		ctx, cancel := context.WithTimeout(r.Context(), p.opt.Heartbeat)
		events := p.srv.EventsSince(ctx, last)
		cancel()
		if r.Context().Err() != nil {
			return
		}
		if len(events) == 0 {
			if last > p.srv.LastEvent() {
				// The gateway restarted under the stream: start again from now.
				last = p.srv.LastEvent()
			}
			_, _ = io.WriteString(w, ": keep-alive\n\n")
		}
		for _, e := range events {
			b, _ := json.Marshal(e)
			_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Type, b)
			last = e.Seq
		}
		flusher.Flush()
	}
}

func (p *Portal) apiSamples(w http.ResponseWriter, r *http.Request) {
	list, err := p.samplesOf(r.PathValue("project"))
	answer(w, http.StatusOK, orEmpty(list), err)
}

// storeProject checks that a project exists and that its kind has the store capability. It gives the project's
// stored name: a caller uses it in place of the request's, so that no request value builds a path.
func (p *Portal) storeProject(name string) (string, error) {
	pr, err := p.project(name)
	if err == nil && !p.stores[pr.Kind] {
		err = fmt.Errorf("%w with samples: the kind %s has no store", errNoProject, pr.Kind)
	}
	return pr.Name, err
}

func (p *Portal) samplesOf(project string) ([]store.Sample, error) {
	project, err := p.storeProject(project)
	if err != nil {
		return nil, err
	}
	return p.store.List(project)
}

// sampleChange runs fn on a sample of a known project, and audits it.
// fn gets the project's stored name.
func (p *Portal) sampleChange(r *http.Request, project, action, name string, fn func(project string) error) error {
	project, err := p.storeProject(project)
	if err != nil {
		return err
	}
	return p.record(r, gateway.AuditEntry{Project: project, Action: action, Target: name}, "refused", fn(project))
}

// upload streams a body into the store and audits it.
func (p *Portal) upload(r *http.Request, project, name string, body io.Reader) (store.Sample, []string, error) {
	project, err := p.storeProject(project)
	if err != nil {
		return store.Sample{}, nil, err
	}
	x, same, err := p.store.Put(project, name, user(r.Context()), body)
	e := gateway.AuditEntry{Project: project, Action: "sample.upload", Target: name}
	if err == nil {
		e.Detail = fmt.Sprintf("sha256 %s, %d bytes", x.SHA256, x.Size)
		defer p.buildOnUpload(project, name)
	}
	return x, same, p.record(r, e, "refused", err)
}

func (p *Portal) apiUpload(w http.ResponseWriter, r *http.Request) {
	x, same, err := p.upload(r, r.PathValue("project"), r.PathValue("name"), r.Body)
	answer(w, http.StatusCreated, map[string]any{"sample": x, "sameContent": same}, err)
}

// sampleUpdate is the body of a PATCH: a field that is missing is kept.
type sampleUpdate struct {
	Tags  []string `json:"tags"`
	Notes *string  `json:"notes"`
}

func (p *Portal) updateSample(r *http.Request, project, name string, u sampleUpdate) (x store.Sample, err error) {
	err = p.sampleChange(r, project, "sample.tag", name, func(project string) (err error) {
		x, err = p.store.Update(project, name, u.Tags, u.Notes)
		return err
	})
	return x, err
}

func (p *Portal) apiUpdateSample(w http.ResponseWriter, r *http.Request) {
	var u sampleUpdate
	if err := decodeJSON(w, r, "sample", &u); err != nil {
		apiError(w, err)
		return
	}
	x, err := p.updateSample(r, r.PathValue("project"), r.PathValue("name"), u)
	answer(w, http.StatusOK, x, err)
}

func (p *Portal) deleteSample(r *http.Request, project, name string) error {
	return p.sampleChange(r, project, "sample.delete", name, func(project string) error { return p.store.Delete(project, name) })
}

func (p *Portal) apiDeleteSample(w http.ResponseWriter, r *http.Request) {
	answer(w, http.StatusNoContent, nil, p.deleteSample(r, r.PathValue("project"), r.PathValue("name")))
}

func (p *Portal) verify(r *http.Request, project, name string) (bool, error) {
	project, err := p.storeProject(project)
	if err != nil {
		return false, err
	}
	ok, err := p.store.Verify(project, name)
	e := gateway.AuditEntry{Project: project, Action: "sample.verify", Target: name}
	if err == nil && !ok {
		e.Result, e.Detail = "mismatch", "the file no longer matches its sha256"
	}
	return ok, p.record(r, e, "failed", err)
}

func (p *Portal) apiVerify(w http.ResponseWriter, r *http.Request) {
	ok, err := p.verify(r, r.PathValue("project"), r.PathValue("name"))
	answer(w, http.StatusOK, map[string]bool{"matches": ok}, err)
}

// download sends a sample's content. A sample tagged no-download is refused (docs/design.md, section 17,
// question 14). Each download is in the audit.
func (p *Portal) download(w http.ResponseWriter, r *http.Request) {
	project, name := r.PathValue("project"), r.PathValue("name")
	project, err := p.storeProject(project)
	if err != nil {
		apiError(w, err)
		return
	}
	f, x, err := p.store.Open(project, name)
	if err != nil {
		apiError(w, err)
		return
	}
	defer func() { _ = f.Close() }()
	e := gateway.AuditEntry{Project: project, Action: "sample.download", Target: name}
	if slices.Contains(x.Tags, "no-download") {
		e.Result, e.Detail = "refused", "the sample is tagged no-download"
		p.audit(r, e)
		apiError(w, fmt.Errorf("%w: the sample is tagged no-download", errNoDownload))
		return
	}
	p.audit(r, e)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	http.ServeContent(w, r, "", x.Uploaded, f)
}

var errNoDownload = errors.New("download refused")
