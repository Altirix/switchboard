package workspace_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gittest"
)

// inspect reads a live session's details.
func (e *env) inspect(project, sid string) (workspace.Details, bool) {
	e.t.Helper()
	live, found := e.srv.LiveSession(project, sid)
	if !found {
		e.t.Fatalf("session %s is not live", sid)
	}
	d, ok, err := workspace.Inspect(context.Background(), live)
	if err != nil {
		e.t.Fatal(err)
	}
	return d, ok
}

func TestInspectGivesTheCommitsNewestFirstAndCountsTheUnsavedFiles(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "write", `{"path":"a.txt","content":"one"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"add a"}`)
	e.mcp.OK("app", sid, "write", `{"path":"b.txt","content":"two"}`)
	e.mcp.OK("app", sid, "write", `{"path":"c.txt","content":"three"}`)

	d, ok := e.inspect("app", sid)

	if !ok {
		t.Fatal("a bound git session must have details")
	}
	if len(d.Commits) != 2 || d.Commits[0].Subject != "add a" || d.Commits[1].Subject != "first" {
		t.Errorf("commits = %+v, want add a then first", d.Commits)
	}
	if head := e.repo(sid, "rev-parse", "HEAD"); d.Commits[0].ID != head {
		t.Errorf("newest commit = %s, want HEAD %s", d.Commits[0].ID, head)
	}
	if d.Commits[0].When.IsZero() {
		t.Error("a commit must have its time")
	}
	if d.Changed != 2 {
		t.Errorf("changed = %d, want the two unsaved files", d.Changed)
	}
}

func TestInspectGivesAtMostTheLastTenCommits(t *testing.T) {
	t.Parallel()
	repo := remote(t)
	seed := filepath.Join(filepath.Dir(repo), "seed")
	for range 12 {
		gittest.Run(t, seed, "commit", "--allow-empty", "--quiet", "-m", "more")
	}
	gittest.Run(t, seed, "push", "--quiet", repo, "HEAD:refs/heads/main")
	e := newEnv(t, repo)
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)

	d, _ := e.inspect("app", sid)

	if len(d.Commits) != 10 {
		t.Errorf("commits = %d, want 10", len(d.Commits))
	}
}

func TestInspectOfAnEmptyRepositoryGivesNoCommits(t *testing.T) {
	t.Parallel()
	bare := filepath.Join(t.TempDir(), "empty.git")
	gittest.Run(t, filepath.Dir(bare), "init", "--quiet", "--bare", bare)
	e := newEnv(t, bare)
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "write", `{"path":"first.txt","content":"1"}`)

	d, ok := e.inspect("app", sid)

	if !ok || len(d.Commits) != 0 || d.Changed != 1 {
		t.Errorf("details = %+v, %v; want no commits and one changed file", d, ok)
	}
}

func TestInspectOfAScratchSessionHasNoDetails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "")
	sid := e.mcp.Open("notes", "")
	e.mcp.OK("notes", sid, "write", `{"path":"n.txt","content":"n"}`)

	_, ok := e.inspect("notes", sid)

	if ok {
		t.Error("a scratch session has no clone to inspect")
	}
}
