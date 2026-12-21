package portal

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
)

const (
	// oldBranch is the age after which a branch without a live session shows as old (docs/portal.md, PO4).
	oldBranch = 14 * 24 * time.Hour
	// maxBranches is the most branches that the page shows.
	maxBranches = 500
	// branchTimeout bounds the git calls of one branches page.
	branchTimeout = 15 * time.Second
)

// branchRow is a branch of a project's cache as the portal shows it (docs/portal.md, section 6i).
type branchRow struct {
	Name   string    `json:"name"`
	Commit string    `json:"commit"`
	When   time.Time `json:"when"`
	// Ahead and Behind count the commits against the base branch.
	Ahead  int `json:"ahead"`
	Behind int `json:"behind"`
	// Session is the live or parked session on the branch, and State its state.
	Session string `json:"session,omitempty"`
	State   string `json:"state,omitempty"`
	Client  string `json:"client,omitempty"`
	// Old is true for a branch without a session whose last commit is older than oldBranch.
	Old bool `json:"old"`
	// Compare is the GitHub compare link, when the repository is on GitHub.
	Compare string `json:"compare,omitempty"`
}

// gitProject gives a project whose kind has a git workspace, by its stored name.
func (p *Portal) gitProject(name string) (gateway.Project, error) {
	pr, err := p.project(name)
	if err == nil && p.kind(pr.Kind).Workspace != "git" {
		err = errNoProject
	}
	return pr, err
}

// branchesOf reads the branches of a project's cache, newest commit first. A project whose cache is not there yet
// has none.
func (p *Portal) branchesOf(ctx context.Context, name string) ([]branchRow, error) {
	pr, err := p.gitProject(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, branchTimeout)
	defer cancel()
	cache := workspace.CacheDir(gateway.ProjectDir(p.stateDir, pr.Name))
	// One git call counts the commits of every branch against the base branch, when the base branch is there and
	// its name fits in a format.
	format, base := "%(refname:lstrip=2)%09%(objectname)%09%(committerdate:unix)", "refs/heads/"+pr.BaseBranch
	if head, _ := p.git.RevParse(ctx, cache, base); head != "" && !strings.ContainsAny(base, "%)") {
		format += "%09%(ahead-behind:" + base + ")"
	}
	out, err := p.git.Run(ctx, cache, "for-each-ref", "--sort=-committerdate", "--count="+strconv.Itoa(maxBranches+1), "--format="+format, "refs/heads/")
	if err != nil {
		return nil, nil // A project without a cache has no branches yet.
	}
	sessions := map[string]gateway.SessionInfo{}
	for _, s := range p.srv.Sessions(pr.Name) {
		if b := s.Branch(); b != "" {
			sessions[b] = s
		}
	}
	var rows []branchRow
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 3 || f[0] == pr.BaseBranch {
			continue
		}
		unix, _ := strconv.ParseInt(f[2], 10, 64)
		row := branchRow{Name: f[0], Commit: f[1], When: time.Unix(unix, 0).UTC(), Compare: compareLink(pr.Repo, pr.BaseBranch, f[0])}
		if len(f) == 4 {
			if c := strings.Fields(f[3]); len(c) == 2 {
				row.Ahead, _ = strconv.Atoi(c[0])
				row.Behind, _ = strconv.Atoi(c[1])
			}
		}
		if s, ok := sessions[f[0]]; ok {
			row.Session, row.State, row.Client = s.Session, string(s.State), s.Client
		}
		row.Old = row.Session == "" && p.opt.Now().Sub(row.When) > oldBranch
		rows = append(rows, row)
	}
	return rows[:min(len(rows), maxBranches)], nil
}

// compareLink gives the GitHub compare page of a branch, or "" when the repository is not on GitHub.
func compareLink(repo, base, branch string) string {
	if path := githubPath(repo); path != "" {
		return "https://github.com/" + path + "/compare/" + base + "..." + branch
	}
	return ""
}

// githubPath gives the "owner/name" of a repository on GitHub, or "" for any other repository.
func githubPath(repo string) string {
	for _, prefix := range []string{"https://github.com/", "ssh://git@github.com/", "git@github.com:"} {
		if path, ok := strings.CutPrefix(repo, prefix); ok {
			path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
			if strings.Count(path, "/") != 1 {
				return ""
			}
			return path
		}
	}
	return ""
}

func (p *Portal) apiBranches(w http.ResponseWriter, r *http.Request) {
	rows, err := p.branchesOf(r.Context(), r.PathValue("project"))
	answer(w, http.StatusOK, rows, err)
}

// branchFilter is one filter chip of the Branches page, with the number of branches that it keeps.
type branchFilter struct {
	Key, Label string
	Count      int
}

// branchFilters are the filters of the Branches page, and what each keeps (docs/portal.md, section 6k).
var branchFilters = map[string]func(branchRow) bool{
	"live":   func(b branchRow) bool { return b.Session != "" && b.State != string(gateway.StateParked) },
	"parked": func(b branchRow) bool { return b.State == string(gateway.StateParked) },
	"old":    func(b branchRow) bool { return b.Old },
}

// branchesPage is the data of the Branches page: the projects with git, the one it shows, the filter and its chips,
// the branches that pass it, and the project's base branch.
type branchesPage struct {
	Projects []gateway.Project
	Project  string
	Filter   string
	Branches []branchRow
	Filters  []branchFilter
	Base     string
}

func (p *Portal) branchesPage(w http.ResponseWriter, r *http.Request) {
	projects, project := p.pickProject(r, func(kind string) bool { return p.kind(kind).Workspace == "git" })
	filter := r.URL.Query().Get("filter")
	if branchFilters[filter] == nil {
		filter = ""
	}
	data := branchesPage{Projects: projects, Project: project, Filter: filter}
	if project != "" {
		rows, err := p.branchesOf(r.Context(), project)
		if err != nil {
			p.missing(w, r, statusOf(err), "branches", "That project does not exist, or has no git workspace.")
			return
		}
		chips := []branchFilter{{"", "All", len(rows)}, {"live", "Live", 0}, {"parked", "Parked", 0}, {"old", "Old", 0}}
		for i := range chips[1:] {
			c := &chips[i+1]
			for _, b := range rows {
				if branchFilters[c.Key](b) {
					c.Count++
				}
			}
		}
		if keep := branchFilters[filter]; keep != nil {
			rows = slices.DeleteFunc(rows, func(b branchRow) bool { return !keep(b) })
		}
		data.Branches, data.Filters = rows, chips
		if pr, err := p.project(project); err == nil {
			data.Base = cmp.Or(pr.BaseBranch, "main")
		}
	}
	p.render(w, r, http.StatusOK, "branches", "Branches", "branches", data)
}

func (p *Portal) branchRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/projects/{project}/branches", p.apiBranches)
	m.HandleFunc("GET "+h+"/branches", p.branchesPage)
}
