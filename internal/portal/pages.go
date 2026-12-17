package portal

import (
	"bytes"
	"cmp"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

type pages struct {
	byName map[string]*template.Template
}

func loadPages() (*pages, error) {
	base, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/_*.html")
	if err != nil {
		return nil, err
	}
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pg := &pages{byName: map[string]*template.Template{}}
	for _, n := range names {
		if strings.HasPrefix(path.Base(n), "_") {
			continue
		}
		t, err := template.Must(base.Clone()).ParseFS(templateFS, n)
		if err != nil {
			return nil, err
		}
		pg.byName[strings.TrimSuffix(path.Base(n), ".html")] = t
	}
	return pg, nil
}

// view is what every page gets.
type view struct {
	Title   string
	Nav     string
	Host    string
	User    string
	SignOut string
	CSRF    string
	Samples bool
	Units   bool
	Changes bool
	// Branches is true when a kind has a git workspace.
	Branches bool
	// Evidence is true when a kind keeps evidence of samples in git.
	Evidence bool
	Banner   *banner
	// Views is true when a kind has a view.
	Views bool
	// Hub is the hub's host, and Hosts the hosts it shows, when the portal has a hub.
	Hub   string
	Hosts []string
	// Endpoints is true when the portal has an Endpoints page.
	Endpoints bool
	Now       time.Time
	Data      any
}

type banner struct {
	Tone, Title, Text string
}

// messages are the banners that a redirect after a change can name. A page shows only these, so a link cannot
// put text on the page.
var messages = map[string]banner{
	"ended":            {"ok", "The session is ending.", "It makes a WIP commit and pushes it. The row leaves when the push is done, or shows Parked."},
	"restarted":        {"ok", "The server process stopped.", "The next tool call starts a new one in the same folder."},
	"discarded":        {"ok", "The parked session was discarded.", "Its folder and its work are gone."},
	"created":          {"ok", "The project was added.", "It is live now. Give agents its MCP address."},
	"removed":          {"ok", "The project was removed.", "Its folder stays in the state folder."},
	"uploaded":         {"ok", "The sample was uploaded.", "Its sha256 is below."},
	"saved":            {"ok", "The tags and notes were saved.", ""},
	"deleted":          {"ok", "The sample was deleted.", "When no project uses its content, the blob goes to the trash."},
	"verified":         {"ok", "The file matches its sha256.", ""},
	"mismatch":         {"danger", "The file does not match its sha256.", "Something changed it. Delete it and upload it again."},
	"duplicate":        {"warn", "The same content is in this project under another name.", "It uses no more space."},
	"name-mismatch":    {"danger", "The typed name does not match.", "Nothing was changed. Type the name exactly."},
	"not-found":        {"danger", "It is gone.", "Another change removed it first."},
	"refused":          {"danger", "The change was refused.", "The audit log has the reason."},
	"upload-too-big":   {"danger", "The file is too large.", "It is over the limit for one file or the project's quota."},
	"upload-exists":    {"danger", "A sample with this name has other content.", "Delete it first, or use another name."},
	"upload-bad-name":  {"danger", "The file name cannot be a sample name.", "A name has no / or control characters and does not start with a dot."},
	"upload-empty":     {"danger", "No file was chosen.", ""},
	"bad-tags":         {"danger", "A tag is not valid.", "A tag is 1 to 40 of a-z, 0-9, - and _."},
	"draining":         {"warn", "The host drains.", "No new session starts. Each live session ends with a WIP push."},
	"resumed":          {"ok", "The host takes new sessions again.", ""},
	"project-draining": {"warn", "The project drains.", "No new session of it starts. Each live session ends with a WIP push."},
	"project-resumed":  {"ok", "The project takes new sessions again.", ""},
	"claim-broken":     {"ok", "The claim was broken.", "The unit is free. Its holder may not take it again, and the gate refuses its push of the unit's files."},
	"lead-set":         {"ok", "The session is the lead.", "It may plan units, reserve them, hold more than one, and resolve any change request."},
	"record-picked":    {"ok", "The record will win its conflict.", "The lead's next merge of records applies it. The lead gets a notice."},
	"reviewed":         {"ok", "The unit is no longer marked ready.", "Its branch stays. Merge it on GitHub when the review is done."},
	"change-resolved":  {"ok", "The change request is resolved.", "The session that asked gets a notice."},
	"lead-cleared":     {"ok", "The project has no lead.", "Workers still claim free units on touch."},
	"cache-analyse":    {"ok", "The analysis started.", "Its cache is ready for every session of the project when the build ends."},
	"cache-purge":      {"ok", "The cache was deleted.", "Analyse makes it again."},
	"render-started":   {"ok", "The render started.", "Reload the page to see the images when it ends."},
	"access-check":     {"ok", "The relay checks the deploy key.", "Reload the page in a few seconds to see the result."},
}

func (p *Portal) render(w http.ResponseWriter, r *http.Request, status int, name, title, nav string, data any) {
	u := user(r.Context())
	v := view{
		Title: title, Nav: nav, Host: p.cfg.Host, User: u, SignOut: p.cfg.SignOutURL, CSRF: p.token(u),
		Samples: len(p.stores) > 0, Units: p.opt.Units != nil, Changes: p.opt.Changes != nil, Branches: len(p.gitKinds) > 0, Evidence: len(p.evidence) > 0, Views: p.views, Endpoints: p.cfg.Endpoints != nil, Now: p.opt.Now(), Data: data,
	}
	if b, ok := messages[r.URL.Query().Get("msg")]; ok {
		v.Banner = &b
	}
	hv := hubOfContext(r.Context())
	v.Hub, v.Hosts = hv.Hub, hv.Hosts
	var buf bytes.Buffer
	if err := p.pages.byName[name].ExecuteTemplate(&buf, "layout", v); err != nil {
		p.opt.Log.Error("portal page", "page", name, "error", err.Error())
		http.Error(w, "The page could not be made. The gateway's log has the reason.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (p *Portal) redirect(w http.ResponseWriter, r *http.Request, to, msg string) {
	if msg != "" {
		sep := "?"
		if strings.Contains(to, "?") {
			sep = "&"
		}
		to += sep + "msg=" + msg
	}
	http.Redirect(w, r, to, http.StatusSeeOther) //nolint:gosec // Every caller builds to from the portal's own paths and escaped values.
}

func (p *Portal) notFound(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such address"})
		return
	}
	p.render(w, r, http.StatusNotFound, "notfound", "Not found", "", nil)
}

func (p *Portal) static(w http.ResponseWriter, r *http.Request) {
	b, err := staticFS.ReadFile("static/" + r.PathValue("file"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if t := mime.TypeByExtension(path.Ext(r.PathValue("file"))); t != "" {
		w.Header().Set("Content-Type", t)
	}
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b) //nolint:gosec // The file is embedded in the binary.
}

// need is one item of "Needs you" on the overview.
type need struct {
	Tone, Label, Title, Text, Link, LinkText string
	Since                                    time.Time
}

type projectRow struct {
	gateway.Project
	Live     int
	Parked   int
	Samples  int
	Draining bool
}

func (p *Portal) projectRows() []projectRow {
	projects := p.srv.Projects()
	rows := make([]projectRow, 0, len(projects))
	parked := map[string]int{}
	for _, s := range p.srv.Sessions("") {
		if s.State == gateway.StateParked {
			parked[s.Project]++
		}
	}
	for _, pr := range projects {
		row := projectRow{Project: pr, Live: p.srv.Live(pr.Name), Parked: parked[pr.Name], Draining: p.srv.Drained(pr.Name).Draining}
		if len(p.stores) > 0 {
			if list, err := p.store.List(pr.Name); err == nil {
				row.Samples = len(list)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func (p *Portal) overview(w http.ResponseWriter, r *http.Request) {
	sessions := p.srv.Sessions("")
	var needs []need
	live, capacity := 0, 0
	for _, s := range sessions {
		if s.State == gateway.StateParked {
			needs = append(needs, need{
				Tone: "warn", Label: "Parked", Title: s.Project + ": " + cmp.Or(s.Branch(), s.Session) + " could not finish",
				Text: strings.TrimSuffix(s.Error, ".") + ". The work is kept.", Link: p.link("/sessions/" + s.Session), LinkText: "Open session", Since: s.Ended,
			})
			continue
		}
		live++
	}
	needs = append(needs, p.hostNeeds()...)
	needs = append(needs, p.endpointNeeds(r.Context())...)
	rows := p.projectRows()
	for _, pr := range rows {
		capacity += pr.MaxSessions
		if pr.Live >= pr.MaxSessions { // A project always has a limit.
			needs = append(needs, need{
				Tone: "warn", Label: "At cap", Title: fmt.Sprintf("%s: %d of %d sessions", pr.Name, pr.Live, pr.MaxSessions),
				Text: "New sessions get HTTP 503 until one ends.", Link: p.link("/sessions?project=" + url.QueryEscape(pr.Name)), LinkText: "Sessions",
			})
		}
	}
	p.render(w, r, http.StatusOK, "overview", "Overview", "overview", map[string]any{
		"Needs": needs, "Live": live, "Capacity": capacity, "Projects": rows, "Kinds": len(p.srv.Kinds()),
		"Recent": p.srv.AuditTail(5, nil),
	})
}

func (p *Portal) sessionsPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, state := q.Get("project"), q.Get("state")
	all := p.srv.Sessions(project)
	var list []gateway.SessionInfo
	for _, s := range all {
		if state == "" || uiState(s, p.opt.Now()).Key == state {
			list = append(list, s)
		}
	}
	p.render(w, r, http.StatusOK, "sessions", "Sessions", "sessions", map[string]any{
		"Sessions": list, "Projects": p.srv.Projects(), "Project": project, "State": state, "Total": len(all),
		"States": []string{"starting", "active", "idle", "broken", "ending", "parked"},
	})
}

func (p *Portal) sessionPage(w http.ResponseWriter, r *http.Request) {
	s, err := p.srv.SessionByID(r.PathValue("id"))
	if err != nil {
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "sessions", "That session is gone. It ended, or the gateway restarted.")
		return
	}
	data := map[string]any{"S": s}
	if p.views && slices.ContainsFunc(p.viewKinds(), func(v viewRow) bool { return v.Kind == s.Kind }) {
		data["View"] = p.link("/views/" + s.Kind)
	}
	if p.opt.Units != nil {
		if lead, err := p.opt.Units.LeadOf(s.Project); err == nil {
			data["Lead"] = lead != nil && lead.Session == s.Session
			data["Units"] = p.hasUnits(s.Kind)
		}
	}
	p.render(w, r, http.StatusOK, "session", cmp.Or(s.Branch(), s.Session), "sessions", data)
}

func (p *Portal) sessionAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	back := p.link("/sessions")
	here := back + "/" + url.PathEscape(id)
	if action == "discard" && r.PostFormValue("confirm") != id {
		p.redirect(w, r, here, "name-mismatch")
		return
	}
	err := p.sessionDo(r, id, action)
	switch {
	case errors.Is(err, gateway.ErrNoSession):
		p.redirect(w, r, back, "not-found")
	case errors.Is(err, errBadRequest):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		p.redirect(w, r, here, "refused")
	case action == "restart":
		p.redirect(w, r, here, "restarted")
	case action == "lead":
		p.redirect(w, r, here, "lead-set")
	case action == "unlead":
		p.redirect(w, r, here, "lead-cleared")
	default:
		p.redirect(w, r, back, map[string]string{"end": "ended", "discard": "discarded"}[action])
	}
}

func (p *Portal) projectsPage(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusOK, "projects", "Projects", "projects", map[string]any{"Projects": p.projectRows()})
}

func (p *Portal) newProjectPage(w http.ResponseWriter, r *http.Request) {
	p.renderNewProject(w, r, http.StatusOK, gateway.Project{BaseBranch: gateway.DefaultBaseBranch}, "")
}

func (p *Portal) renderNewProject(w http.ResponseWriter, r *http.Request, status int, pr gateway.Project, problem string) {
	kinds := slices.DeleteFunc(p.srv.Kinds(), func(k gateway.KindInfo) bool { return !k.Projects })
	p.render(w, r, status, "newproject", "New project", "projects", map[string]any{
		"Kinds": kinds, "P": pr, "Problem": problem, "MCPBase": p.mcpAddress("<name>"),
	})
}

func (p *Portal) createProject(w http.ResponseWriter, r *http.Request) {
	pr := gateway.Project{
		Name: strings.TrimSpace(r.PostFormValue("name")), Kind: r.PostFormValue("kind"),
		Repo: strings.TrimSpace(r.PostFormValue("repo")), BaseBranch: strings.TrimSpace(r.PostFormValue("baseBranch")),
	}
	if n, err := strconv.Atoi(r.PostFormValue("maxSessions")); err == nil {
		pr.MaxSessions = n
	}
	added, err := p.addProject(r, pr)
	if err != nil {
		p.renderNewProject(w, r, statusOf(err), pr, strings.TrimPrefix(err.Error(), errBadRequest.Error()+": "))
		return
	}
	p.redirect(w, r, p.link("/projects/"+added.Name), "created")
}

func (p *Portal) projectPage(w http.ResponseWriter, r *http.Request) {
	pr, err := p.project(r.PathValue("project"))
	if err != nil {
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "projects", "That project does not exist.")
		return
	}
	var kind gateway.KindInfo
	for _, k := range p.srv.Kinds() {
		if k.Name == pr.Kind {
			kind = k
		}
	}
	data := map[string]any{
		"P": pr, "Kind": kind, "MCP": p.mcpAddress(pr.Name), "Sessions": p.srv.Sessions(pr.Name),
		"Recent":   p.srv.AuditTail(10, func(e gateway.AuditEntry) bool { return e.Project == pr.Name }),
		"Draining": p.srv.Drained(pr.Name).Draining,
	}
	if p.stores[pr.Kind] {
		used, _ := p.store.Used(pr.Name)
		data["Used"], data["Quota"] = used, p.store.Quota
	}
	p.keyData(pr, data)
	p.render(w, r, http.StatusOK, "project", pr.Name, "projects", data)
}

func (p *Portal) removeProject(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("project")
	here := p.link("/projects/" + url.PathEscape(name))
	switch {
	case r.PostFormValue("confirm") != name:
		p.redirect(w, r, here, "name-mismatch")
	case p.removeProjectNamed(r, name) != nil:
		p.redirect(w, r, here, "refused")
	default:
		p.redirect(w, r, p.link("/projects"), "removed")
	}
}

func (p *Portal) kindsPage(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusOK, "kinds", "Kinds", "kinds", map[string]any{"Kinds": p.srv.Kinds()})
}

func (p *Portal) auditPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.render(w, r, http.StatusOK, "audit", "Audit", "audit", map[string]any{
		"Entries": p.srv.AuditTail(200, auditFilter(r)), "Project": q.Get("project"), "Actor": q.Get("actor"), "Action": q.Get("action"),
	})
}

// pickProject gives the projects whose kind has the capability, and the project that the page shows: the one in
// the query, or else the first.
func (p *Portal) pickProject(r *http.Request, capability string) ([]gateway.Project, string) {
	has := map[string]bool{}
	for _, k := range p.srv.Kinds() {
		has[k.Name] = k.Has(capability)
	}
	out := slices.DeleteFunc(p.srv.Projects(), func(pr gateway.Project) bool { return !has[pr.Kind] })
	project := r.URL.Query().Get("project")
	if project == "" && len(out) > 0 {
		project = out[0].Name
	}
	return out, project
}

func (p *Portal) samplesPage(w http.ResponseWriter, r *http.Request) {
	projects, project := p.pickProject(r, "store")
	data := map[string]any{"Projects": projects, "Project": project, "MaxFile": p.store.MaxFile, "Quota": p.store.Quota}
	if project != "" {
		stored, err := p.storeProject(project)
		list, _ := p.samplesOf(stored)
		if err != nil {
			p.render(w, r, http.StatusNotFound, "notfound", "Not found", "samples", "That project does not exist.")
			return
		}
		used, _ := p.store.Used(stored)
		data["Samples"], data["Used"] = list, used
	}
	p.render(w, r, http.StatusOK, "samples", "Samples", "samples", data)
}

// uploadForm takes a multipart upload from the page without JavaScript. It streams the file part; the form token is
// in the address, because the body is not read before the check.
func (p *Portal) uploadForm(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	back := p.samplesLink(project)
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "the upload must be multipart/form-data", http.StatusBadRequest)
		return
	}
	part, err := nextFile(mr)
	if err != nil {
		p.redirect(w, r, back, "upload-empty")
		return
	}
	x, same, err := p.upload(r, project, part.FileName(), part)
	switch {
	case errors.Is(err, store.ErrTooLarge), errors.Is(err, store.ErrQuota):
		p.redirect(w, r, back, "upload-too-big")
	case errors.Is(err, store.ErrExists):
		p.redirect(w, r, back, "upload-exists")
	case errors.Is(err, store.ErrName):
		p.redirect(w, r, back, "upload-bad-name")
	case err != nil:
		p.redirect(w, r, back, "refused")
	case len(same) > 0:
		p.redirect(w, r, p.sampleLink(project, x), "duplicate")
	default:
		p.redirect(w, r, p.sampleLink(project, x), "uploaded")
	}
}

func nextFile(mr *multipart.Reader) (*multipart.Part, error) {
	for {
		part, err := mr.NextPart()
		if err != nil {
			return nil, err
		}
		if part.FormName() == "file" && part.FileName() != "" {
			return part, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(part, 1<<20))
	}
}

func (p *Portal) samplesLink(project string) string {
	return p.link("/samples?project=" + url.QueryEscape(project))
}

func (p *Portal) sampleLink(project string, x store.Sample) string {
	return p.link("/samples/" + x.SHA256 + "?project=" + url.QueryEscape(project) + "&name=" + url.QueryEscape(x.Name))
}

// sampleByHash finds a project's sample by its sha256, and by name when two have the same content. It also gives
// the project's samples.
func (p *Portal) sampleByHash(r *http.Request) (string, store.Sample, []store.Sample, error) {
	project, err := p.storeProject(r.URL.Query().Get("project"))
	if err != nil {
		return r.URL.Query().Get("project"), store.Sample{}, nil, err
	}
	list, err := p.samplesOf(project)
	if err != nil {
		return project, store.Sample{}, nil, err
	}
	name := r.URL.Query().Get("name")
	i := slices.IndexFunc(list, func(x store.Sample) bool {
		return x.SHA256 == r.PathValue("sha") && (name == "" || x.Name == name)
	})
	if i < 0 {
		return project, store.Sample{}, nil, store.ErrNotFound
	}
	return project, list[i], list, nil
}

func (p *Portal) samplePage(w http.ResponseWriter, r *http.Request) {
	project, x, list, err := p.sampleByHash(r)
	if err != nil {
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "samples", "That sample is not in this project.")
		return
	}
	var same []string
	for _, o := range list {
		if o.SHA256 == x.SHA256 && o.Name != x.Name {
			same = append(same, o.Name)
		}
	}
	p.render(w, r, http.StatusOK, "sample", x.Name, "samples", map[string]any{
		"Project": project, "X": x, "Same": same, "NoDownload": slices.Contains(x.Tags, "no-download"),
		"Cache":    p.cacheEntry(project, x.Name),
		"Evidence": p.evidenceLink(project, x),
		"Download": "/api/v1/projects/" + url.PathEscape(project) + "/samples/" + url.PathEscape(x.Name) + "/content",
	})
}

func (p *Portal) sampleAction(w http.ResponseWriter, r *http.Request) {
	project, x, _, err := p.sampleByHash(r)
	if err != nil {
		p.redirect(w, r, p.samplesLink(project), "not-found")
		return
	}
	here := p.sampleLink(project, x)
	switch r.PathValue("action") {
	case "verify":
		ok, err := p.verify(r, project, x.Name)
		p.redirect(w, r, here, map[bool]string{true: "verified", false: "mismatch"}[ok && err == nil])
	case "edit":
		notes := strings.TrimSpace(r.PostFormValue("notes"))
		// An empty list, not nil, clears the tags.
		tags := orEmpty(strings.FieldsFunc(strings.ToLower(r.PostFormValue("tags")), func(c rune) bool { return c == ',' || c == ' ' }))
		if _, err := p.updateSample(r, project, x.Name, sampleUpdate{Tags: tags, Notes: &notes}); err != nil {
			p.redirect(w, r, here, "bad-tags")
			return
		}
		p.redirect(w, r, here, "saved")
	case "delete":
		if r.PostFormValue("confirm") != x.Name {
			p.redirect(w, r, here, "name-mismatch")
			return
		}
		if err := p.deleteSample(r, project, x.Name); err != nil {
			p.redirect(w, r, here, "refused")
			return
		}
		p.redirect(w, r, p.samplesLink(project), "deleted")
	case "analyse", "purge":
		method := map[string]string{"analyse": http.MethodPost, "purge": http.MethodDelete}[r.PathValue("action")]
		if _, err := p.cacheDo(r, method, project, x.Name); err != nil {
			p.redirect(w, r, here, "refused")
			return
		}
		p.redirect(w, r, here, "cache-"+r.PathValue("action"))
	default:
		p.notFound(w, r)
	}
}
