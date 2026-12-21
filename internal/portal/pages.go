package portal

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/runner"
)

//go:embed templates/*.html
var templateFS embed.FS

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

// view gives what every page of this portal gets.
func (p *Portal) view(r *http.Request, title, nav string, data any) view {
	u := user(r.Context())
	v := view{
		Title: title, Nav: nav, Host: p.cfg.Host, User: u, SignOut: p.cfg.SignOutURL, CSRF: p.token(u),
		Samples: p.hasStore, Units: p.opt.Units != nil, Changes: p.opt.Changes != nil, Branches: p.hasGit, Evidence: len(p.evidence) > 0, Views: p.hasViews, Endpoints: p.cfg.Endpoints != nil, Now: p.opt.Now(), Data: data,
	}
	if b, ok := messages[r.URL.Query().Get("msg")]; ok {
		v.Banner = &b
	}
	hv := hubOfContext(r.Context())
	v.Hub, v.Hosts = hv.Hub, hv.Hosts
	return v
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
	"updated":          {"ok", "The project was changed.", "New sessions use the change. A new repository starts a new cache."},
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
	"host-added":       {"ok", "The host was added.", "The hub reads it now. Its token is kept in the state folder and not shown again."},
	"host-replaced":    {"ok", "The host was changed.", "The hub reads it again now."},
	"host-removed":     {"ok", "The host was removed.", "The hub no longer reads it. Its gateway goes on running."},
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
	"limits-saved":     {"ok", "The limits were saved.", "Units that start from now get them. Units that run keep theirs."},
	"limits-refused":   {"danger", "The limits were refused.", "Give a size such as 512M or 2G and a number of tasks, at or below the cap. Leave a field empty to take the cap."},
	"access-check":     {"ok", "The relay checks the deploy key.", "Reload the page in a few seconds to see the result."},
	"scope-updated":    {"ok", "The scope was changed.", "The edge's check uses the change now. Each gateway gets it at once, or at its next read."},
	"scope-removed":    {"ok", "The scope was removed.", "Its key stopped working. An edge with a cache stops it when the cache time ends."},
	"key-rotation":     {"warn", "The relay deletes the deploy key and makes a new one.", "Reload the page to see the new key. Then replace the deploy key on the git host."},
}

func (p *Portal) render(w http.ResponseWriter, r *http.Request, status int, name, title, nav string, data any) {
	v := p.view(r, title, nav, data)
	if wantsData(r) {
		writeData(w, status, v, name)
		return
	}
	page, err := p.html(name, v)
	if err != nil {
		p.opt.Log.Error("portal page", "page", name, "error", err.Error())
		http.Error(w, "The page could not be made. The gateway's log has the reason.", http.StatusInternalServerError)
		return
	}
	p.secure(w.Header())
	writePage(w, status, page)
}

// html makes a page from its template.
func (p *Portal) html(name string, v view) (*bytes.Buffer, error) {
	buf := &bytes.Buffer{}
	return buf, p.pages.byName[name].ExecuteTemplate(buf, "layout", v)
}

// writePage writes a page that the caller made. The caller sets the headers that protect the portal's origin.
func writePage(w http.ResponseWriter, status int, page *bytes.Buffer) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = page.WriteTo(w)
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
	p.missing(w, r, http.StatusNotFound, "", "")
}

// missing shows the page of a thing that is not there, with the status and a text that says what.
func (p *Portal) missing(w http.ResponseWriter, r *http.Request, status int, nav, text string) {
	p.render(w, r, status, "notfound", "Not found", nav, text)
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
	// Cache counts the samples by the state of their analysis cache, when the kind has the cache.
	Cache map[string]int
	// Relay is the relay's state, when the kind uses the relay. RelayKnown is false before its first report.
	Relay      *relaycap.ProjectState
	RelayKnown bool
}

func (p *Portal) projectRows(ctx context.Context) []projectRow {
	projects := p.srv.Projects()
	rows := make([]projectRow, 0, len(projects))
	for _, pr := range projects {
		st := p.srv.Drained(pr.Name)
		row := projectRow{Project: pr, Live: st.Live, Parked: st.Parked, Draining: st.Draining}
		if p.hasStore {
			list, _ := p.store.List(pr.Name)
			row.Samples, row.Cache = len(list), map[string]int{}
			for _, state := range p.cacheStates(pr, list) {
				row.Cache[state]++
			}
		}
		if p.usesRelay(pr.Kind) {
			st, ok := p.opt.Relay.State(ctx, pr.Name)
			row.Relay, row.RelayKnown = &st, ok
		}
		rows = append(rows, row)
	}
	return rows
}

func (p *Portal) overview(w http.ResponseWriter, r *http.Request) {
	hosts := p.hostRows(r.Context())
	own := hosts[0].Info
	var needs []need
	for _, s := range own.Sessions {
		if s.State == gateway.StateParked {
			needs = append(needs, need{
				Tone: "warn", Label: "Parked", Title: s.Project + ": " + cmp.Or(s.Branch(), s.Session) + " could not finish",
				Text: strings.TrimSuffix(s.Error, ".") + ". The work is kept.", Link: p.link("/sessions/" + s.Session), LinkText: "Open session", Since: s.Ended,
			})
		}
	}
	needs = append(needs, hostNeeds(hosts)...)
	needs = append(needs, p.scopeNeeds()...)
	needs = append(needs, p.endpointNeeds(r.Context())...)
	for _, pr := range own.Projects {
		if pr.Live >= pr.Max { // A project always has a limit.
			needs = append(needs, need{
				Tone: "warn", Label: "At cap", Title: fmt.Sprintf("%s: %d of %d sessions", pr.Name, pr.Live, pr.Max),
				Text: "New sessions get HTTP 503 until one ends.", Link: p.link("/sessions?project=" + url.QueryEscape(pr.Name)), LinkText: "Sessions",
			})
		}
	}
	p.render(w, r, http.StatusOK, "overview", "Overview", "overview", map[string]any{
		"Needs": needs, "Lab": labOf(hosts), "Recent": p.srv.AuditTail(5, nil),
	})
}

// labProject is a project of one host, as a row of the overview.
type labProject struct {
	HostProject
	Host string
	// Down is true when the host does not answer now: the row shows its last known values.
	Down bool
}

// labSum is what the overview adds up over the hosts that answered at least once.
type labSum struct {
	Hosts []hostRow
	// Live and Capacity are the sessions of all hosts and the sum of their limits. PerHost names each host's live
	// sessions, such as "rea 5".
	Live, Capacity int
	PerHost        []string
	Projects       []labProject
	Kinds          int
}

func labOf(rows []hostRow) labSum {
	lab := labSum{Hosts: rows}
	for _, row := range rows {
		if !row.Known {
			continue
		}
		lab.Live += row.Info.Live
		lab.Capacity += row.Info.Max
		lab.PerHost = append(lab.PerHost, fmt.Sprintf("%s %d", row.Name, row.Info.Live))
		lab.Kinds += len(row.Info.Kinds)
		for _, hp := range row.Info.Projects {
			lab.Projects = append(lab.Projects, labProject{HostProject: hp, Host: row.Name, Down: row.Down != ""})
		}
	}
	return lab
}

// sessionPage is the data of a session's page.
type sessionPage struct {
	S gateway.SessionInfo
	// Args is true when the page shows the arguments of the calls.
	Args bool
	// Start is the commit that the session's workspace started at, and Compare a link to its changes on the git host.
	Start, Compare string
	// Work is what the session's clone holds now, or WorkError why it could not be read.
	Work      *workspace.Details
	WorkError string
	// View links the session's view. Lead is true when the session is its project's lead, and Units when its kind
	// has units.
	View        string
	Lead, Units bool
}

func (p *Portal) sessionPage(w http.ResponseWriter, r *http.Request) {
	s, err := p.srv.SessionByID(r.PathValue("id"))
	if err != nil {
		p.missing(w, r, http.StatusNotFound, "sessions", "That session is gone. It ended, or the gateway restarted.")
		return
	}
	data := &sessionPage{S: s}
	p.sessionWork(r, s, data)
	if v := p.kind(s.Kind).View; v != nil {
		switch {
		case !v.PerSession():
			data.View = p.link("/views/" + s.Kind)
		case hasDisplay(s):
			data.View = p.link("/views/" + s.Kind + "/" + s.Session)
		}
	}
	if p.opt.Units != nil {
		if lead, err := p.opt.Units.LeadOf(r.Context(), s.Project); err == nil {
			data.Lead = lead != nil && lead.Session == s.Session
			data.Units = p.kind(s.Kind).Has(unitscap.Name)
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

// projectsPage is the data of the Projects page.
type projectsPage struct{ Projects []projectRow }

func (p *Portal) projectsPage(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusOK, "projects", "Projects", "projects", projectsPage{Projects: p.projectRows(r.Context())})
}

func (p *Portal) newProjectPage(w http.ResponseWriter, r *http.Request) {
	p.renderNewProject(w, r, http.StatusOK, gateway.Project{BaseBranch: gateway.DefaultBaseBranch}, "", "")
}

// newProjectPage is the data of the new project form: the kinds that take projects, the typed project, its memory
// per session as typed, and why the last try failed.
type newProjectPage struct {
	Kinds   []gateway.KindInfo
	P       gateway.Project
	Mem     string
	Problem string
	// MCPBase is the MCP address of a project, with <name> for its name.
	MCPBase string
}

// renderNewProject shows the new project form with the typed project. mem is the typed memory per session, which a
// refused form shows as it was typed.
func (p *Portal) renderNewProject(w http.ResponseWriter, r *http.Request, status int, pr gateway.Project, mem, problem string) {
	kinds := slices.DeleteFunc(p.srv.Kinds(), func(k gateway.KindInfo) bool { return !k.Projects })
	p.render(w, r, status, "newproject", "New project", "projects", newProjectPage{
		Kinds: kinds, P: pr, Mem: mem, Problem: problem, MCPBase: p.mcpAddress("<name>"),
	})
}

// projectForm reads the new project form.
func projectForm(r *http.Request) (gateway.Project, error) {
	pr := gateway.Project{
		Name: strings.TrimSpace(r.PostFormValue("name")), Kind: r.PostFormValue("kind"),
		Repo: strings.TrimSpace(r.PostFormValue("repo")), BaseBranch: strings.TrimSpace(r.PostFormValue("baseBranch")),
	}
	if n, err := strconv.Atoi(r.PostFormValue("maxSessions")); err == nil {
		pr.MaxSessions = n
	}
	mem, err := memoryField(r)
	pr.MemoryMax = mem
	return pr, err
}

func (p *Portal) createProject(w http.ResponseWriter, r *http.Request) {
	pr, err := projectForm(r)
	var added gateway.Project
	if err == nil {
		added, err = p.addProject(r, pr)
	}
	if err != nil {
		p.renderNewProject(w, r, statusOf(err), pr, r.PostFormValue("memoryMax"), problemText(err))
		return
	}
	if ns, _ := p.projectScope(r, p.cfg.Host, added.Name); ns != nil {
		p.showKey(w, r, *ns, "The project "+added.Name+" was added. Its scope has a key.")
		return
	}
	p.redirect(w, r, p.link("/projects/"+added.Name), "created")
}

// memoryField reads the memory per session of a project form, such as 2G. Empty gives 0: the kind's limit.
func memoryField(r *http.Request) (int64, error) {
	n, err := runner.ParseBytes(strings.TrimSpace(r.PostFormValue("memoryMax")))
	if err != nil {
		return 0, badRequest("memory per session: %s", err.Error())
	}
	return n, nil
}

func (p *Portal) projectPage(w http.ResponseWriter, r *http.Request) {
	pr, err := p.project(r.PathValue("project"))
	if err != nil {
		p.missing(w, r, http.StatusNotFound, "projects", "That project does not exist.")
		return
	}
	p.showProject(w, r, http.StatusOK, pr, pr, "", "")
}

// projectPage is the data of a project's page.
type projectPage struct {
	P    gateway.Project
	Kind gateway.KindInfo
	// MCP is the project's MCP address, and Endpoints the addresses of its kind's named endpoints.
	MCP       string
	Endpoints map[string]string
	Sessions  []gateway.SessionInfo
	Recent    []gateway.AuditEntry
	Draining  bool
	// Edit is the edit form's project, Mem its memory per session as typed, and Problem why the last edit failed.
	Edit     gateway.Project
	Mem      string
	Problem  string
	Editable bool
	Kinds    []gateway.KindInfo
	// Scopes are the scopes that hold the project.
	Scopes []string
	// Used and Files are the project's samples, and Quota their limit, when its kind has the store. Quota is 0
	// without the store.
	Used, Quota int64
	Files       int
	// Key is the deploy key, when the kind uses the relay. KeysPage adds it on GitHub.
	Key      *relaycap.DeployKey
	KeysPage string
}

// showProject shows a project's page. The edit form holds edit and mem, the memory per session as it was typed, and
// problem says why the last edit was refused.
func (p *Portal) showProject(w http.ResponseWriter, r *http.Request, status int, pr, edit gateway.Project, mem, problem string) {
	var kind gateway.KindInfo
	for _, k := range p.srv.Kinds() {
		if k.Name == pr.Kind {
			kind = k
		}
	}
	data := &projectPage{
		P: pr, Kind: kind, MCP: p.mcpAddress(pr.Name), Endpoints: p.endpointAddresses(pr), Sessions: p.srv.Sessions(pr.Name),
		Recent:   p.srv.AuditTail(10, func(e gateway.AuditEntry) bool { return e.Project == pr.Name }),
		Draining: p.srv.Drained(pr.Name).Draining, Edit: edit, Problem: problem, Editable: kind.Projects,
		Kinds: []gateway.KindInfo{kind}, Mem: mem,
		Scopes: p.srv.HeldScopes()[pr.Name],
	}
	if p.kind(pr.Kind).Has("store") {
		used, _ := p.store.Used(pr.Name)
		files, _ := p.store.List(pr.Name)
		data.Used, data.Quota, data.Files = used, p.store.Quota, len(files)
	}
	p.keyData(r.Context(), pr, data)
	p.render(w, r, status, "project", pr.Name, "projects", data)
}

// editProject takes the edit form of a project's page. The form sends every field, so each is in the change. A
// refused change shows the page again with the typed values and the reason.
func (p *Portal) editProject(w http.ResponseWriter, r *http.Request) {
	pr, err := p.project(r.PathValue("project"))
	if err != nil {
		p.missing(w, r, http.StatusNotFound, "projects", "That project does not exist.")
		return
	}
	edit := pr
	edit.Repo = strings.TrimSpace(r.PostFormValue("repo"))
	edit.BaseBranch = strings.TrimSpace(r.PostFormValue("baseBranch"))
	edit.Protected = strings.FieldsFunc(r.PostFormValue("protected"), func(c rune) bool { return c == ',' || unicode.IsSpace(c) })
	edit.MaxSessions = 0 // Empty gives the kind's limit.
	if n, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("maxSessions"))); err == nil {
		edit.MaxSessions = n
	}
	mem, err := memoryField(r)
	edit.MemoryMax = mem
	change := gateway.ProjectChange{Repo: &edit.Repo, BaseBranch: &edit.BaseBranch, Protected: &edit.Protected, MaxSessions: &edit.MaxSessions, MemoryMax: &edit.MemoryMax}
	if err == nil {
		_, err = p.updateProject(r, pr.Name, projectEdit{ProjectChange: change})
	}
	if err != nil {
		p.showProject(w, r, statusOf(err), pr, edit, r.PostFormValue("memoryMax"), problemText(err))
		return
	}
	p.redirect(w, r, p.link("/projects/"+url.PathEscape(pr.Name)), "updated")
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

// auditShown is how many audit entries the Audit page shows.
const auditShown = 200

// auditPage is the data of the Audit page: the newest entries that pass the filter, how many pass it, and the filter.
type auditPage struct {
	Entries                []gateway.AuditEntry
	Count                  int
	Project, Actor, Action string
	Refused                bool
}

func (p *Portal) auditPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	all := p.srv.AuditTail(math.MaxInt, auditFilter(r))
	p.render(w, r, http.StatusOK, "audit", "Audit", "audit", auditPage{
		Entries: all[:min(len(all), auditShown)], Count: len(all), Project: q.Get("project"), Actor: q.Get("actor"),
		Action: q.Get("action"), Refused: refusedOnly(q),
	})
}

// pickProject gives the projects whose kind passes keep, and the project that the page shows: the one in the query,
// or else the first.
func (p *Portal) pickProject(r *http.Request, keep func(kind string) bool) ([]gateway.Project, string) {
	out := slices.DeleteFunc(p.srv.Projects(), func(pr gateway.Project) bool { return !keep(pr.Kind) })
	project := r.URL.Query().Get("project")
	if project == "" && len(out) > 0 {
		project = out[0].Name
	}
	return out, project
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
