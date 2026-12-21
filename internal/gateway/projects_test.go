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

	"github.com/Altirix/switchboard/internal/state"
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
	if err := e.srv.RemoveProject(t.Context(), "app"); !errors.Is(err, ErrProjectBusy) {
		t.Errorf("remove with a session: %v", err)
	}
	srv2 := mustNew(t, e.cfg, Options{})
	if names := projectNames(srv2.Projects()); !slices.Equal(names, []string{"app", "p"}) {
		t.Errorf("projects after a restart = %v", names)
	}
	e.srv.session(sid).end("test")
	must(t, e.srv.RemoveProject(t.Context(), "app"))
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
	got, err := e.srv.AddProject(e.t.Context(), p)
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
		if _, err := e.srv.AddProject(t.Context(), p); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := e.srv.AddProject(t.Context(), Project{Name: "app", Kind: "code"}); !errors.Is(err, ErrProjectExists) {
		t.Errorf("twice: %v", err)
	}
	for _, name := range []string{"p", "nope"} {
		if err := e.srv.RemoveProject(t.Context(), name); err == nil {
			t.Errorf("remove %s: no error", name)
		}
	}
}

func TestAnOldProjectsFileIsImportedOnceAndThenMirrored(t *testing.T) {
	t.Parallel()
	cfg := projectEnv(t).cfg
	cfg.StateDir = t.TempDir()
	path := filepath.Join(cfg.StateDir, "projects.json")
	writeFile(t, path, `{"version":1,"projects":[{"name":"app","kind":"code"}]}`)

	srv := mustNew(t, cfg, Options{})

	got := srv.project("app")
	if got == nil || len(got.ID) != 26 {
		t.Fatalf("imported project = %+v", got)
	}
	if b := readFile(t, path); !strings.Contains(b, got.ID) {
		t.Errorf("the mirror does not hold the ID:\n%s", b)
	}
	// The store wins over the mirror after the first start.
	writeFile(t, path, `{"version":1,"projects":[]}`)
	if again := mustNew(t, cfg, Options{}).project("app"); again == nil || again.ID != got.ID {
		t.Errorf("after a restart = %+v; want ID %s", again, got.ID)
	}
}

func TestTheProjectsMirrorFollowsEachChange(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	path := filepath.Join(e.cfg.StateDir, "projects.json")

	p, err := e.srv.AddProject(t.Context(), Project{Name: "app", Kind: "code"})
	must(t, err)
	if b := readFile(t, path); !strings.Contains(b, p.ID) {
		t.Errorf("after add:\n%s", b)
	}
	must(t, e.srv.RemoveProject(t.Context(), "app"))
	if b := readFile(t, path); strings.Contains(b, p.ID) {
		t.Errorf("after remove:\n%s", b)
	}
}

func TestAnOldProjectsFileThatIsNotValidStopsTheStart(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"not json":    `{`,
		"version":     `{"version":2,"projects":[]}`,
		"bad project": `{"version":1,"projects":[{"name":"x","kind":"nope"}]}`,
		"a folder":    "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := projectEnv(t).cfg
			cfg.StateDir = t.TempDir()
			path := filepath.Join(cfg.StateDir, "projects.json")
			if body == "" {
				must(t, os.Mkdir(path, 0o700))
			} else {
				writeFile(t, path, body)
			}
			if _, err := New(cfg, Options{}); err == nil {
				t.Error("New must fail")
			}
		})
	}
}

// brokenStore closes the gateway's store, so that each save fails.
func brokenStore(t *testing.T, e *env) {
	t.Helper()
	must(t, e.srv.State().Close())
}

func TestAProjectThatCannotBeSavedIsNotAdded(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	brokenStore(t, e)

	_, err := e.srv.AddProject(t.Context(), Project{Name: "app", Kind: "code"})

	if names := projectNames(e.srv.Projects()); err == nil || !slices.Equal(names, []string{"p"}) {
		t.Errorf("add = %v, projects = %v", err, names)
	}
}

func TestRemoveProjectSaveFailure(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	brokenStore(t, e)
	if err := e.srv.RemoveProject(t.Context(), "app"); err == nil {
		t.Error("RemoveProject must fail when it cannot save")
	}
	if names := projectNames(e.srv.Projects()); !slices.Equal(names, []string{"app", "p"}) {
		t.Errorf("projects = %v", names)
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
	stored, err := loadProjects(t.Context(), e.srv.State(), e.cfg.StateDir)
	must(t, err)
	if names := projectNames(stored); !slices.Equal(names, []string{"a", "b", "c", "d", "e"}) {
		t.Errorf("stored order = %v", names)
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
		if _, err := e.srv.AddProject(t.Context(), Project{Name: "thief", Kind: "code", Repo: repo}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := e.srv.AddProject(t.Context(), Project{Name: "app", Kind: "code", Repo: filepath.Join(t.TempDir(), "app.git")}); err != nil {
		t.Errorf("a local repo outside the state folder: %v", err)
	}
}

func TestARemovedProjectTakesTheCapabilitiesStateWithIt(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	var claims state.Coll[string] = state.ProjectScope + "claims"
	must(t, e.srv.State().Update(t.Context(), func(tx *state.Tx) error { return claims.Put(tx, "app", "held") }))

	must(t, e.srv.RemoveProject(t.Context(), "app"))

	if _, found, err := claims.Read(t.Context(), e.srv.State(), "app"); found || err != nil {
		t.Errorf("the claims of a removed project are kept: %v", err)
	}
}

// The gateway makes the session's id after it looked the project up, so the removal here comes in between.
func TestAProjectRemovedDuringInitializeGetsNoSession(t *testing.T) {
	t.Parallel()
	var e *env
	e = newEnv(t, func(c *Config, o *Options) {
		k := c.Kinds["p"]
		k.Projects = true
		c.Kinds["code"] = k
		o.NewID = func() string {
			must(t, e.srv.RemoveProject(t.Context(), "app"))
			return "S0001"
		}
	})
	e.addProject(Project{Name: "app", Kind: "code"})

	r := e.inApp().do(http.MethodPost, "", initBody)

	if r.status == http.StatusOK || e.srv.session("S0001") != nil {
		t.Errorf("initialize = %d %s, want a refusal and no session", r.status, r.body)
	}
}
