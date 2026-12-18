package portal

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/render"
)

// This file is the render views (docs/design.md, section 12.6): the images of a project's commit, made by the kind's
// render command, with a commit picker and an overlay of the base branch.

// maxCommits is how many commits of a branch the commit picker lists.
const maxCommits = 20

// commitRow is a commit of the picker.
type commitRow struct {
	Hash    string
	Short   string
	When    time.Time
	Subject string
}

// renderView is the data of a render view's page.
type renderView struct {
	Kind     string
	Projects []gateway.Project
	Project  string
	Branches []string
	Branch   string
	Commits  []commitRow
	Commit   string
	// Base is the head of the project's base branch, and BaseRender its render, when Diff is on.
	Base       string
	Diff       bool
	Render     render.Render
	BaseRender *render.Render
	Error      string
	// Session is the live session that writes the branch, or "".
	Session string
	// Changed are the files that differ from the base branch, at most maxChanged. More says that there are more.
	Changed []changedFile
	More    bool
}

// maxChanged is how many changed files the render view lists.
const maxChanged = 50

// changedFile is a file that a commit changed since the base branch.
type changedFile struct {
	Path   string
	Change string
}

// changeWords name the status letters of git diff --name-status.
var changeWords = map[byte]string{'A': "Added", 'D': "Deleted", 'M': "Changed", 'T': "Type changed"}

// renderRoutes are the render endpoints, when a kind has a render view.
func (p *Portal) renderRoutes(m *http.ServeMux, h string) {
	if p.renders == nil {
		return
	}
	m.HandleFunc("GET /api/v1/projects/{project}/renders/{commit}", p.apiRender)
	m.HandleFunc("POST /api/v1/projects/{project}/renders/{commit}", p.apiRender)
	m.HandleFunc("POST "+h+"/views/{kind}/render", p.renderForm)
	m.HandleFunc("GET "+h+"/views/{kind}/images/{project}/{commit}/{file...}", p.renderImage)
}

// renderProject gives a project whose kind has a render view.
func (p *Portal) renderProject(name string) (gateway.Project, error) {
	pr, err := p.project(name)
	if err != nil {
		return pr, err
	}
	_, err = p.renders.View(pr)
	return pr, err
}

// renderDo gives (GET) or starts (POST) the render of a commit. A start is in the audit.
func (p *Portal) renderDo(r *http.Request, method, project, commit string) (render.Render, error) {
	pr, err := p.renderProject(project)
	if err != nil {
		return render.Render{}, err
	}
	if method == http.MethodPost {
		out, err := p.renders.Start(r.Context(), pr, commit)
		return out, p.record(r, gateway.AuditEntry{Project: pr.Name, Action: "render.start", Target: commit}, "refused", err)
	}
	return p.renders.Get(r.Context(), pr, commit)
}

func (p *Portal) apiRender(w http.ResponseWriter, r *http.Request) {
	out, err := p.renderDo(r, r.Method, r.PathValue("project"), r.PathValue("commit"))
	answer(w, map[bool]int{true: http.StatusAccepted, false: http.StatusOK}[r.Method == http.MethodPost], out, err)
}

// renderLink is the render page of a kind, with its query.
func (p *Portal) renderLink(kind string, q url.Values) string {
	return p.link("/views/"+url.PathEscape(kind)) + "?" + q.Encode()
}

// renderForm starts the render of the picked commit and, for the overlay, of the base branch's head.
func (p *Portal) renderForm(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	q := url.Values{}
	for _, k := range []string{"project", "branch", "commit", "diff"} {
		if v := r.PostFormValue(k); v != "" {
			q.Set(k, v)
		}
	}
	here := p.renderLink(kind, q)
	for _, commit := range []string{r.PostFormValue("commit"), r.PostFormValue("base")} {
		if commit == "" {
			continue
		}
		if _, err := p.renderDo(r, http.MethodPost, r.PostFormValue("project"), commit); err != nil {
			p.redirect(w, r, here, "refused")
			return
		}
	}
	p.redirect(w, r, here, "render-started")
}

// renderImage serves one image of a ready render. An SVG can hold a script, so the answer gets a sandbox policy: the
// page shows it in an img, and a browser that opens it on its own runs nothing.
func (p *Portal) renderImage(w http.ResponseWriter, r *http.Request) {
	pr, err := p.renderProject(r.PathValue("project"))
	if err != nil || pr.Kind != r.PathValue("kind") {
		p.notFound(w, r)
		return
	}
	path, ctype, err := p.renders.Image(r.Context(), pr, r.PathValue("commit"), r.PathValue("file"))
	if err != nil {
		p.notFound(w, r)
		return
	}
	f, err := os.Open(path) //nolint:gosec // G304: the path is a file of the render's manifest.
	if err != nil {
		p.notFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// renderData fills the render page from the query: the project, the branch, the commit and the overlay.
func (p *Portal) renderData(ctx context.Context, kind string, q url.Values) renderView {
	v := renderView{Kind: kind, Diff: q.Get("diff") == "1"}
	for _, pr := range p.srv.Projects() {
		if pr.Kind == kind {
			v.Projects = append(v.Projects, pr)
		}
	}
	i := slices.IndexFunc(v.Projects, func(pr gateway.Project) bool { return pr.Name == q.Get("project") })
	if len(v.Projects) == 0 {
		return v
	}
	pr := v.Projects[max(i, 0)]
	v.Project = pr.Name
	base := cmp.Or(pr.BaseBranch, "main")
	v.Branches = []string{base}
	branches, _ := p.branchesOf(ctx, pr.Name)
	for _, b := range branches {
		v.Branches = append(v.Branches, b.Name)
	}
	v.Branch = q.Get("branch")
	if !slices.Contains(v.Branches, v.Branch) {
		// The newest branch is the agents' latest work. Without one, the base branch.
		v.Branch = v.Branches[min(1, len(v.Branches)-1)]
	}
	cache := workspace.CacheDir(gateway.ProjectDir(p.stateDir, pr.Name))
	v.Commits = p.commitsOf(ctx, cache, v.Branch)
	if len(v.Commits) == 0 {
		v.Error = "The cache of this project has no commits on " + v.Branch + " yet."
		return v
	}
	v.Commit = q.Get("commit")
	if !slices.ContainsFunc(v.Commits, func(c commitRow) bool { return c.Hash == v.Commit }) {
		v.Commit = v.Commits[0].Hash
	}
	var err error
	if v.Render, err = p.renders.Get(ctx, pr, v.Commit); err != nil {
		v.Error = err.Error()
		return v
	}
	for _, s := range p.srv.Sessions(pr.Name) {
		if s.Branch() == v.Branch {
			v.Session = s.Session
		}
	}
	if head, err := p.git.RevParse(ctx, cache, "refs/heads/"+base); err == nil && head != v.Commit {
		v.Base = head
		v.Changed, v.More = p.changedSince(ctx, cache, head, v.Commit)
		if v.Diff {
			if b, err := p.renders.Get(ctx, pr, head); err == nil {
				v.BaseRender = &b
			}
		}
	}
	return v
}

// commitsOf gives the newest commits of a branch of a cache.
func (p *Portal) commitsOf(ctx context.Context, cache, branch string) []commitRow {
	out, err := p.git.Run(ctx, cache, "log", "-n", strconv.Itoa(maxCommits), "--format=%H%x09%ct%x09%s", "refs/heads/"+branch, "--")
	if err != nil {
		return nil
	}
	var rows []commitRow
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}
		unix, _ := strconv.ParseInt(f[1], 10, 64)
		rows = append(rows, commitRow{Hash: f[0], Short: f[0][:min(len(f[0]), 10)], When: time.Unix(unix, 0).UTC(), Subject: f[2]})
	}
	return rows
}

// changedSince gives the files that commit changed since it left base, at most maxChanged, and whether there are
// more.
func (p *Portal) changedSince(ctx context.Context, cache, base, commit string) ([]changedFile, bool) {
	out, err := p.git.Run(ctx, cache, "diff", "--name-status", "--no-renames", base+"..."+commit, "--")
	if err != nil {
		return nil, false
	}
	var files []changedFile
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(line, "\t", 2)
		if len(f) != 2 {
			continue
		}
		files = append(files, changedFile{Path: f[1], Change: cmp.Or(changeWords[f[0][0]], f[0])})
	}
	return files[:min(len(files), maxChanged)], len(files) > maxChanged
}

// renderPage is the page of a kind with a render view.
func (p *Portal) renderPage(w http.ResponseWriter, r *http.Request, kind string) {
	ctx, cancel := context.WithTimeout(r.Context(), branchTimeout)
	defer cancel()
	p.render(w, r, http.StatusOK, "render", kind, "views", p.renderData(ctx, kind, r.URL.Query()))
}
