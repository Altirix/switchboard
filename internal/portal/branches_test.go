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

// seedCache makes a project's cache with main, a fresh branch one commit ahead and an old one.
func (e *env) seedCache(project string) {
	e.t.Helper()
	cache := workspace.CacheDir(gateway.ProjectDir(e.state, project))
	seed := e.t.TempDir()
	git := gitx.Git{}
	run := func(dir string, env []string, args ...string) {
		e.t.Helper()
		cmd := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)
		if _, err := git.RunEnv(context.Background(), dir, env, cmd...); err != nil {
			e.t.Fatal(err)
		}
	}
	old := []string{"GIT_COMMITTER_DATE=2001-01-01T00:00:00Z", "GIT_AUTHOR_DATE=2001-01-01T00:00:00Z"}
	run(seed, nil, "init", "--quiet", "--bare", cache)
	run(seed, nil, "init", "--quiet", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "README"), []byte("hello\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	run(seed, old, "add", "README")
	run(seed, old, "commit", "--quiet", "-m", "first")
	run(seed, old, "branch", "stale")
	run(seed, nil, "checkout", "--quiet", "-b", "fresh")
	run(seed, nil, "commit", "--quiet", "--allow-empty", "-m", "second")
	run(seed, nil, "push", "--quiet", cache, "main", "stale", "fresh")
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
