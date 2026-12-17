package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
)

// gitRun runs git with a fixed author, and with more environment variables.
func gitRun(t *testing.T, dir string, env []string, args ...string) {
	t.Helper()
	cmd := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)
	if _, err := (gitx.Git{}).RunEnv(context.Background(), dir, env, cmd...); err != nil {
		t.Fatal(err)
	}
}

// seedRepo makes a project's cache with the files on main, and returns the work tree that pushed them.
func (e *env) seedRepo(project string, files map[string]string, env []string) (seed, cache string) {
	e.t.Helper()
	cache = workspace.CacheDir(gateway.ProjectDir(e.state, project))
	seed = e.t.TempDir()
	gitRun(e.t, seed, nil, "init", "--quiet", "--bare", cache)
	gitRun(e.t, seed, nil, "init", "--quiet", "-b", "main", seed)
	for name, text := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(seed, name)), 0o700); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, name), []byte(text), 0o600); err != nil {
			e.t.Fatal(err)
		}
	}
	gitRun(e.t, seed, env, "add", ".")
	gitRun(e.t, seed, env, "commit", "--quiet", "-m", "first")
	gitRun(e.t, seed, nil, "push", "--quiet", cache, "main")
	return seed, cache
}

// seedCache makes a project's cache with main, a fresh branch one commit ahead and an old one.
func (e *env) seedCache(project string) {
	e.t.Helper()
	seed, cache := e.seedRepo(project, map[string]string{"README": "hello\n"},
		[]string{"GIT_COMMITTER_DATE=2001-01-01T00:00:00Z", "GIT_AUTHOR_DATE=2001-01-01T00:00:00Z"})
	gitRun(e.t, seed, nil, "branch", "stale")
	gitRun(e.t, seed, nil, "checkout", "--quiet", "-b", "fresh")
	gitRun(e.t, seed, nil, "commit", "--quiet", "--allow-empty", "-m", "second")
	gitRun(e.t, seed, nil, "push", "--quiet", cache, "stale", "fresh")
}

func TestBranches(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.srv.AddProject(gateway.Project{Name: "fw", Kind: "flaky", Repo: "https://github.com/acme/fw.git"}); err != nil {
		t.Fatal(err)
	}
	e.addProject("plain", "code")

	// No cache yet: the page says so, the API gives an empty list.
	contains(t, e.get("/local/branches?project=fw", http.StatusOK), "No branches")
	e.seedCache("fw")

	body := e.get("/local/branches?project=fw", http.StatusOK)
	contains(t, body, "fresh", "stale", "https://github.com/acme/fw/compare/main...fresh", "Old")
	old := e.get("/local/branches?project=fw&filter=old", http.StatusOK)
	contains(t, old, "stale")
	if strings.Contains(old, "compare/main...fresh") {
		t.Error("the old filter shows a fresh branch")
	}

	var rows []branchRow
	if err := json.Unmarshal([]byte(e.get("/api/v1/projects/fw/branches", http.StatusOK)), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Name != "fresh" || rows[0].Ahead != 1 || rows[0].Old || !rows[1].Old {
		t.Errorf("rows = %+v", rows)
	}
	e.get("/api/v1/projects/plain/branches", http.StatusNotFound)
	e.get("/local/branches?project=plain", http.StatusNotFound)
}

func TestCompareLink(t *testing.T) {
	t.Parallel()
	for repo, want := range map[string]string{
		"git@github.com:acme/fw.git":      "https://github.com/acme/fw/compare/main...b",
		"ssh://git@github.com/acme/fw/":   "https://github.com/acme/fw/compare/main...b",
		"https://github.com/acme":         "",
		"https://git.example/acme/fw.git": "",
	} {
		if got := compareLink(repo, "main", "b"); got != want {
			t.Errorf("compareLink(%q) = %q, want %q", repo, got, want)
		}
	}
}
