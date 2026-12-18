package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// projectEnv has the kind "p" without projects and the kind "code" with projects.
func projectEnv(t *testing.T) *env {
	t.Helper()
	return newEnv(t, func(c *Config, _ *Options) {
		k := c.Kinds["p"]
		k.Projects = true
		c.Kinds["code"] = k
	})
}

func TestAddAndRemoveProject(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	got := e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/app.git", Protected: []string{"release", "main"}, MaxSessions: 99})
	if got.BaseBranch != "main" || got.MaxSessions != DefaultMaxSessions {
		t.Errorf("defaults: %+v", got)
	}
	if pb := got.ProtectedBranches(); !slices.Equal(pb, []string{"main", "release"}) {
		t.Errorf("protected = %v", pb)
	}
	if names := projectNames(e.srv.Projects()); !slices.Equal(names, []string{"app", "p"}) {
		t.Errorf("projects = %v", names)
	}
	// The project is live at once, and survives a restart.
	q := *e
	q.url = e.http.URL + "/app/mcp"
	sid := q.open()
	if err := e.srv.RemoveProject("app"); !errors.Is(err, ErrProjectBusy) {
		t.Errorf("remove with a session: %v", err)
	}
	srv2 := mustNew(t, e.cfg, Options{})
	if names := projectNames(srv2.Projects()); !slices.Equal(names, []string{"app", "p"}) {
		t.Errorf("projects after a restart = %v", names)
	}
	e.srv.session(sid).end("test")
	must(t, e.srv.RemoveProject("app"))
	if r := q.do(http.MethodPost, "", initBody); r.status != http.StatusNotFound {
		t.Errorf("a removed project answers %d", r.status)
	}
	if names := projectNames(mustNew(t, e.cfg, Options{}).Projects()); !slices.Equal(names, []string{"p"}) {
		t.Errorf("projects after remove and restart = %v", names)
	}
}

// addProject adds a project that the test needs.
func (e *env) addProject(p Project) Project {
	e.t.Helper()
	got, err := e.srv.AddProject(p)
	must(e.t, err)
	return got
}

func projectNames(ps []Project) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out
}

func TestAddProjectErrors(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	for name, p := range map[string]Project{
		"bad name":          {Name: "App", Kind: "code"},
		"unknown kind":      {Name: "x", Kind: "nope"},
		"kind without":      {Name: "x", Kind: "p"},
		"bad base":          {Name: "x", Kind: "code", BaseBranch: "a..b"},
		"bad protected":     {Name: "x", Kind: "code", Protected: []string{"-x"}},
		"control character": {Name: "x", Kind: "code", Repo: "a\nb"},
		"twice":             {Name: "app", Kind: "code"},
		"a kind's name":     {Name: "p", Kind: "code"},
	} {
		if _, err := e.srv.AddProject(p); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := e.srv.AddProject(Project{Name: "app", Kind: "code"}); !errors.Is(err, ErrProjectExists) {
		t.Errorf("twice: %v", err)
	}
	for _, name := range []string{"p", "nope"} {
		if err := e.srv.RemoveProject(name); err == nil {
			t.Errorf("remove %s: no error", name)
		}
	}
}

func TestProjectsFileErrors(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	path := projectsPath(e.cfg.StateDir)
	for name, body := range map[string]string{
		"not json":    `{`,
		"version":     `{"version":2,"projects":[]}`,
		"bad project": `{"version":1,"projects":[{"name":"x","kind":"nope"}]}`,
	} {
		writeFile(t, path, body)
		if _, err := New(e.cfg, Options{}); err == nil {
			t.Errorf("%s: New must fail", name)
		}
	}
	must(t, os.Remove(path))
	must(t, os.Mkdir(path, 0o700))
	if _, err := New(e.cfg, Options{}); err == nil {
		t.Error("a folder in place of the file must fail")
	}
	// Saving fails: the project is not added.
	if _, err := e.srv.AddProject(Project{Name: "app", Kind: "code"}); err == nil {
		t.Error("AddProject must fail when it cannot save")
	}
	if names := projectNames(e.srv.Projects()); !slices.Equal(names, []string{"p"}) {
		t.Errorf("projects = %v", names)
	}
}

func TestRemoveProjectSaveFailure(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	path := projectsPath(e.cfg.StateDir)
	must(t, os.Remove(path))
	must(t, os.Mkdir(path, 0o700))
	writeFile(t, filepath.Join(path, "x"), "")
	if err := e.srv.RemoveProject("app"); err == nil {
		t.Error("RemoveProject must fail when it cannot save")
	}
	if names := projectNames(e.srv.Projects()); !slices.Equal(names, []string{"app", "p"}) {
		t.Errorf("projects = %v", names)
	}
}

func TestWriteFileAtomicError(t *testing.T) {
	t.Parallel()
	if err := WriteFileAtomic("/proc/switchboard-cannot-write/x", nil); err == nil || !strings.Contains(err.Error(), "write") {
		t.Errorf("err = %v", err)
	}
}

func TestEventLog(t *testing.T) {
	t.Parallel()
	l := newEventLog(2)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if got := l.since(ctx, 0); got != nil {
		t.Errorf("empty log = %v", got)
	}
	for _, b := range []string{"a", "b", "c"} {
		l.add(Event{Branch: b})
	}
	got := l.since(context.Background(), 0)
	if len(got) != 2 || got[0].Seq != 2 || got[1].Branch != "c" {
		t.Errorf("since 0 = %+v", got)
	}
	if got := l.since(context.Background(), 2); len(got) != 1 || got[0].Seq != 3 {
		t.Errorf("since 2 = %+v", got)
	}
	done := make(chan []Event)
	go func() { done <- l.since(context.Background(), 3) }()
	select {
	case got := <-done:
		t.Fatalf("since must wait for a new event, but gave %+v", got)
	case <-time.After(20 * time.Millisecond):
	}
	l.add(Event{Branch: "d"})
	select {
	case got := <-done:
		if len(got) != 1 || got[0].Branch != "d" {
			t.Errorf("woken = %+v", got)
		}
	case <-time.After(wait):
		t.Fatal("since did not wake")
	}
}

func TestProjectLimitsAndOrder(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	for _, c := range []struct {
		name      string
		max, want int
	}{{"b", 0, 3}, {"a", 1, 1}, {"d", 3, 3}, {"c", 4, 3}, {"e", -1, 3}} {
		p := e.addProject(Project{Name: c.name, Kind: "code", MaxSessions: c.max})
		if p.MaxSessions != c.want {
			t.Errorf("maxSessions %d gives %d, want %d", c.max, p.MaxSessions, c.want)
		}
	}
	stored, err := loadProjects(e.cfg.StateDir)
	must(t, err)
	if names := projectNames(stored); !slices.Equal(names, []string{"a", "b", "c", "d", "e"}) {
		t.Errorf("stored order = %v", names)
	}
	b, err := os.ReadFile(projectsPath(e.cfg.StateDir))
	if err != nil || !strings.HasPrefix(string(b), "{\n  \"version\": 1,") || !strings.HasSuffix(string(b), "}\n") {
		t.Errorf("projects.json = %s, %v", b, err)
	}
}

// A project's repo on the gateway's own host must not be in the gateway's state folder, where the cache of another
// project is. A local repo outside it still works.
func TestARepoInTheStateFolderIsRefused(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	state := e.srv.cfg.StateDir
	for name, repo := range map[string]string{
		"an absolute path":      filepath.Join(state, "projects", "p", "cache.git"),
		"a file address":        "file://" + filepath.Join(state, "projects", "p", "cache.git"),
		"a relative path":       "../p/cache.git",
		"a path with an escape": "file://" + filepath.Join(state, "%70rojects"),
	} {
		if _, err := e.srv.AddProject(Project{Name: "thief", Kind: "code", Repo: repo}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := e.srv.AddProject(Project{Name: "app", Kind: "code", Repo: filepath.Join(t.TempDir(), "app.git")}); err != nil {
		t.Errorf("a local repo outside the state folder: %v", err)
	}
}
