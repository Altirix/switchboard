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
	"strconv"
	"strings"

	"github.com/Altirix/switchboard/internal/authz"
	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/conf"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/render"
	"github.com/Altirix/switchboard/internal/store"
)

// routes registers the portal's paths. Each feature registers its own, in its own file.
func (p *Portal) routes() {
	m := http.NewServeMux()
	h := "/" + p.cfg.Host
	p.coreRoutes(m, h)
	p.hubRoutes(m)
	p.drainRoutes(m, h)
	p.branchRoutes(m, h)
	p.evidenceRoutes(m, h)
	p.resourceRoutes(m, h)
	p.keyRoutes(m, h)
	if p.scopes != nil {
		p.scopeRoutes(m)
	}
	p.limitRoutes(m, h)
	p.cacheRoutes(m)
	p.changeRoutes(m, h)
	if p.cfg.Endpoints != nil {
		p.endpointRoutes(m)
	}
	if len(p.stores) > 0 {
		p.sampleRoutes(m, h)
	}
	if p.opt.Units != nil {
		p.unitRoutes(m, h)
		p.recordRoutes(m)
	}
	if p.views {
		p.viewRoutes(m, h)
	}
	m.HandleFunc("/", p.notFound)
	p.mux, p.peerMux = m, p.peerRoutes()
}

// coreRoutes are the projects, the sessions, the kinds, the audit and the overview.
func (p *Portal) coreRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/projects", p.apiProjects)
	m.HandleFunc("POST /api/v1/projects", jsonAPI("project", http.StatusCreated, p.apiAddProject))
	m.HandleFunc("PATCH /api/v1/projects/{project}", jsonAPI("project", http.StatusOK, p.apiUpdateProject))
	m.HandleFunc("DELETE /api/v1/projects/{project}", p.apiRemoveProject)
	m.HandleFunc("GET /api/v1/projects/{project}/sessions", p.apiSessions)
	m.HandleFunc("GET /api/v1/sessions", p.apiSessions)
	m.HandleFunc("GET /api/v1/sessions/{id}", p.apiSession)
	m.HandleFunc("POST /api/v1/sessions/{id}/end", p.apiSessionDo("end"))
	m.HandleFunc("POST /api/v1/sessions/{id}/restart", p.apiSessionDo("restart"))
	m.HandleFunc("DELETE /api/v1/sessions/{id}", p.apiSessionDo("discard"))
	m.HandleFunc("GET /api/v1/kinds", p.apiKinds)
	m.HandleFunc("GET /api/v1/audit", p.apiAudit)
	m.HandleFunc("GET /api/v1/events", p.apiEvents)
	m.HandleFunc("GET /static/{file...}", p.static)
	m.HandleFunc("GET /{$}", p.overview)
	if p.hosts.open {
		m.HandleFunc("GET /sessions", p.allSessionsPage)
	} else {
		// A peer shows only its own host: the hub has the page of all hosts.
		m.HandleFunc("GET /sessions", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, h+"/sessions?"+r.URL.RawQuery, http.StatusSeeOther) //nolint:gosec // The path is the portal's own; only the query is the client's.
		})
	}
	m.HandleFunc("GET "+h+"/{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusSeeOther) })
	m.HandleFunc("GET "+h+"/sessions", p.sessionsPage)
	m.HandleFunc("GET "+h+"/sessions/{id}", p.sessionPage)
	m.HandleFunc("POST "+h+"/sessions/{id}/{action}", p.sessionAction)
	m.HandleFunc("GET "+h+"/projects", p.projectsPage)
	m.HandleFunc("GET "+h+"/projects/new", p.newProjectPage)
	m.HandleFunc("POST "+h+"/projects", p.createProject)
	m.HandleFunc("GET "+h+"/projects/{project}", p.projectPage)
	m.HandleFunc("POST "+h+"/projects/{project}/edit", p.editProject)
	m.HandleFunc("POST "+h+"/projects/{project}/remove", p.removeProject)
	m.HandleFunc("GET "+h+"/kinds", p.kindsPage)
	m.HandleFunc("GET "+h+"/audit", p.auditPage)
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

// jsonAPI makes an API handler that reads a JSON body into a T, gives it to do, and answers with do's result and
// the status, or with the error.
func jsonAPI[T any](what string, status int, do func(r *http.Request, body T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body T
		if err := decodeJSON(w, r, what, &body); err != nil {
			apiError(w, err)
			return
		}
		v, err := do(r, body)
		answer(w, status, v, err)
	}
}

// decodeJSON reads a small JSON body with known fields only into v.
func decodeJSON(w http.ResponseWriter, r *http.Request, what string, v any) error {
	if err := conf.DecodeFrom(http.MaxBytesReader(w, r.Body, 64<<10), v); err != nil {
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
		errors.Is(err, unitscap.ErrNotHeld), errors.Is(err, sharedcap.ErrNoChange), errors.Is(err, recordscap.ErrNoConflict), errors.Is(err, render.ErrNotFound),
		errors.Is(err, gateway.ErrNoKind), errors.Is(err, errNoHost), errors.Is(err, authz.ErrNoScope):
		return http.StatusNotFound
	case errors.Is(err, gateway.ErrProjectExists), errors.Is(err, gateway.ErrProjectBusy), errors.Is(err, gateway.ErrProjectChanged),
		errors.Is(err, store.ErrExists), errors.Is(err, errHostExists), errors.Is(err, errHostNix), errors.Is(err, authz.ErrExists),
		errors.Is(err, cachecap.ErrBuilding), errors.Is(err, gateway.ErrNoRunner):
		return http.StatusConflict
	case errors.Is(err, store.ErrTooLarge), errors.Is(err, store.ErrQuota), errors.As(err, &mbe):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errNoDownload):
		return http.StatusForbidden
	case errors.Is(err, store.ErrName), errors.Is(err, store.ErrBadTags), errors.Is(err, store.ErrNotesSize), errors.Is(err, errBadRequest), errors.Is(err, authz.ErrName), errors.Is(err, authz.ErrInvalid):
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

// problemText is an error's text for a page, without its "bad request" or "invalid scope" start.
func problemText(err error) string {
	text := strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")
	return strings.TrimPrefix(text, authz.ErrInvalid.Error()+": ")
}

// ProjectInfo is a project as the API gives it.
type ProjectInfo struct {
	gateway.Project
	Live       int    `json:"live"`
	MCPAddress string `json:"mcpAddress"`
	// Endpoints are the addresses of the kind's named endpoints, by name.
	Endpoints map[string]string `json:"endpoints,omitempty"`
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
		out = append(out, ProjectInfo{Project: pr, Live: p.srv.Live(pr.Name), MCPAddress: p.mcpAddress(pr.Name), Endpoints: p.endpointAddresses(pr)})
	}
	writeJSON(w, http.StatusOK, out)
}

// badRequestUnless marks err as a bad request, unless it is one of the errors keep.
func badRequestUnless(err error, keep ...error) error {
	if err == nil {
		return nil
	}
	for _, k := range keep {
		if errors.Is(err, k) {
			return err
		}
	}
	return badRequest("%s", err.Error())
}

func (p *Portal) addProject(r *http.Request, pr gateway.Project) (gateway.Project, error) {
	added, err := p.srv.AddProject(r.Context(), pr)
	err = p.record(r, gateway.AuditEntry{Project: pr.Name, Action: "project.create", Target: pr.Kind}, "refused", err)
	return added, badRequestUnless(err, gateway.ErrProjectExists)
}

func (p *Portal) apiAddProject(r *http.Request, pr gateway.Project) (any, error) {
	added, err := p.addProject(r, pr)
	if err != nil {
		return nil, err
	}
	created := ProjectCreated{ProjectInfo: ProjectInfo{Project: added, MCPAddress: p.mcpAddress(added.Name)}}
	created.Scope, created.ScopeError = p.projectScope(r, p.cfg.Host, added.Name)
	return created, nil
}

// projectEdit is the body of PATCH /api/v1/projects/{project}. The name and the kind may be in it, as GET gives
// them, but they must not change.
type projectEdit struct {
	gateway.ProjectChange
	Name *string `json:"name,omitempty"`
	Kind *string `json:"kind,omitempty"`
}

// updateProject changes a project and audits the change with the names of the changed fields.
func (p *Portal) updateProject(r *http.Request, name string, edit projectEdit) (gateway.Project, error) {
	pr, err := p.project(name)
	if err != nil {
		return gateway.Project{}, err
	}
	var updated gateway.Project
	var changed []string
	if (edit.Name != nil && *edit.Name != pr.Name) || (edit.Kind != nil && *edit.Kind != pr.Kind) {
		err = errors.New("the name and the kind of a project cannot change: remove the project and add it again")
	} else {
		updated, changed, err = p.srv.UpdateProject(r.Context(), pr.Name, edit.ProjectChange)
	}
	entry := gateway.AuditEntry{Project: pr.Name, Action: "project.update", Detail: cmp.Or(strings.Join(changed, ", "), "no change")}
	err = p.record(r, entry, "refused", err)
	return updated, badRequestUnless(err, gateway.ErrProjectBusy, gateway.ErrProjectChanged)
}

func (p *Portal) apiUpdateProject(r *http.Request, edit projectEdit) (any, error) {
	updated, err := p.updateProject(r, r.PathValue("project"), edit)
	return ProjectInfo{Project: updated, Live: p.srv.Live(updated.Name), MCPAddress: p.mcpAddress(updated.Name)}, err
}

// removeProjectNamed removes a project, then its samples, so that a new project with the same name starts empty.
func (p *Portal) removeProjectNamed(r *http.Request, name string) error {
	err := p.srv.RemoveProject(r.Context(), name)
	if err == nil {
		p.projectGone(r, p.cfg.Host, name)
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
		err = p.setLead(r.Context(), s, action == "lead")
	default:
		return badRequest("no action %q", action)
	}
	return p.record(r, gateway.AuditEntry{Project: s.Project, Session: id, Action: "session." + action, Target: s.Branch()}, "failed", err)
}

// apiSessionDo is the API of one action on a session.
func (p *Portal) apiSessionDo(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		answer(w, http.StatusAccepted, nil, p.sessionDo(r, r.PathValue("id"), action))
	}
}

func (p *Portal) apiKinds(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.srv.Kinds())
}

func auditFilter(r *http.Request) func(gateway.AuditEntry) bool {
	q := r.URL.Query()
	project, actor, action, refused := q.Get("project"), q.Get("actor"), q.Get("action"), refusedOnly(q)
	return func(e gateway.AuditEntry) bool {
		return (project == "" || e.Project == project) && (actor == "" || e.Actor == actor) && (action == "" || e.Action == action) &&
			(!refused || e.Result != "ok")
	}
}

// refusedOnly reads the "Refused only" filter of the audit: refused=1, which the page's chip turns over with
// toggle=refused.
func refusedOnly(q url.Values) bool {
	on := q.Get("refused") == "1"
	if q.Get("toggle") == "refused" {
		on = !on
	}
	return on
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

var errNoDownload = errors.New("download refused")
