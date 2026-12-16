package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestRunIgnoresTheRepositorysHooksAndConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := Git{Name: "Gate", Email: "gate@example.com"}
	dir := t.TempDir()
	// A hook and a config that a session could write. Neither may run.
	marker := filepath.Join(t.TempDir(), "ran")
	hooks := filepath.Join(dir, "myhooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil { //nolint:gosec // G306: a hook must be executable.
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := g.RunSteps(ctx, dir, []string{"init", "--quiet"}, []string{"config", "core.hooksPath", hooks}, []string{"config", "user.name", "Mallory"},
		[]string{"config", "core.fsmonitor", "touch " + marker}, []string{"add", "f"}, []string{"commit", "--quiet", "-m", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("a hook or fsmonitor ran")
	}
	out, err := g.Run(ctx, dir, "log", "-1", "--format=%an <%ae>|%cn")
	if err != nil || strings.TrimSpace(out) != "Gate <gate@example.com>|Gate" {
		t.Errorf("author = %q, %v", out, err)
	}
	id, err := g.RevParse(ctx, dir, "HEAD")
	if err != nil || len(id) != 40 {
		t.Errorf("RevParse HEAD = %q, %v", id, err)
	}
	if id, err := g.RevParse(ctx, dir, "refs/heads/nothing"); err != nil || id != "" {
		t.Errorf("RevParse of a missing ref = %q, %v", id, err)
	}
}

func TestDefaultsAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := Git{}
	dir := t.TempDir()
	if _, err := g.Run(ctx, dir, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	if out, err := g.Run(ctx, dir, "var", "GIT_AUTHOR_IDENT"); err != nil || !strings.HasPrefix(out, "switchboard <switchboard@localhost>") {
		t.Errorf("default ident = %q, %v", out, err)
	}
	_, err := g.Run(ctx, dir, "nosuchcommand")
	var ge *Error
	if !errors.As(err, &ge) || !IsExit(err, 1) || !strings.Contains(err.Error(), "git nosuchcommand: exit status 1: git: 'nosuchcommand'") {
		t.Errorf("err = %v", err)
	}
	if errors.Unwrap(err) == nil {
		t.Error("Unwrap must give the exit error")
	}
	long := &Error{Args: []string{"x"}, Stderr: strings.Repeat("e", 3000), Err: errors.New("boom")}
	if msg := long.Error(); len(msg) != len("git x: boom: ")+2003 || !strings.HasSuffix(msg, "...") {
		t.Errorf("long stderr gives %d bytes", len(msg))
	}
	exact := &Error{Args: []string{"x"}, Stderr: strings.Repeat("e", 2000), Err: errors.New("boom")}
	if strings.HasSuffix(exact.Error(), "...") {
		t.Error("2000 bytes of stderr must not be cut")
	}
	if IsExit(errors.New("x"), 1) {
		t.Error("IsExit of a plain error")
	}
	if _, err := g.RevParse(ctx, t.TempDir(), "HEAD"); err == nil {
		t.Error("RevParse outside a repository must fail")
	}
	if _, err := (Git{Path: "/nonexistent/git"}).Run(ctx, dir, "status"); err == nil || IsExit(err, 1) {
		t.Errorf("a missing git = %v", err)
	}
	if _, err := g.RunEnv(ctx, dir, []string{"GIT_DIR=/nonexistent"}, "status"); err == nil {
		t.Error("RunEnv must pass the extra environment")
	}
	if err := g.RunSteps(ctx, dir, []string{"nosuchcommand"}, []string{"init", "--quiet", "never"}); err == nil {
		t.Error("RunSteps must stop at the first error")
	} else if _, serr := os.Stat(filepath.Join(dir, "never")); !os.IsNotExist(serr) {
		t.Errorf("RunSteps ran a step after an error: %v", serr)
	}
}

func TestEnsureBare(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := Git{}
	dir := filepath.Join(t.TempDir(), "c.git")
	if err := EnsureBare(ctx, g, dir); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBare(ctx, g, dir); err != nil {
		t.Fatalf("second EnsureBare = %v", err)
	}
	for key, want := range map[string]string{"gc.auto": "0", "receive.denyNonFastForwards": "true", "receive.denyDeletes": "true", "core.bare": "true"} {
		if got, err := g.Run(ctx, dir, "config", key); err != nil || strings.TrimSpace(got) != want {
			t.Errorf("%s = %q, %v", key, got, err)
		}
	}
	if err := EnsureBare(ctx, g, "/proc/switchboard-cannot-write/c.git"); err == nil {
		t.Error("an unwritable folder must fail")
	}
	// A folder in the cache's place that is not a repository.
	bad := filepath.Join(t.TempDir(), "c.git")
	if err := os.MkdirAll(filepath.Join(bad, "junk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBare(ctx, g, bad); err == nil {
		t.Error("a folder that is not a repository must fail")
	}
	if err := EnsureBare(ctx, Git{Path: "/nonexistent/git"}, filepath.Join(t.TempDir(), "c.git")); err == nil {
		t.Error("a missing git must fail")
	}
	// Many callers at once: one makes the repository, and every one gets it.
	many := filepath.Join(t.TempDir(), "c.git")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			if err := EnsureBare(ctx, g, many); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	entries, err := os.ReadDir(filepath.Dir(many))
	if err != nil || len(entries) != 1 {
		t.Errorf("temporary folders must go: %v, %v", entries, err)
	}
}
