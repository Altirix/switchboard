package render

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
)

// script is the render command of the tests: it copies the SVG files of the tree, and writes a log that is not an
// image. The tree's link is a plain file, so cat gives its target.
const script = `set -e
cp "$1"/*.svg "$2"/
cat "$1"/link > "$2"/link.txt
test -z "$FAIL"`

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := (gitx.Git{}).Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// setup gives a manager with a project "board" of a kind with a render view, and the commit of its cache's main.
func setup(t *testing.T, env map[string]string) (*Manager, gateway.Project, string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	cfg := gateway.Config{StateDir: state, Kinds: map[string]gateway.Kind{
		"cad": {View: &gateway.ViewConfig{
			Type: gateway.ViewRender, Command: []string{sh, "-c", script, "render", "{src}", "{out}"},
			Env: env, Timeout: gateway.Duration(30e9), MaxBytes: 1 << 20,
		}},
		"plain": {},
	}}
	p := gateway.Project{Name: "board", Kind: "cad"}
	cache := workspace.CacheDir(gateway.ProjectDir(state, p.Name))
	seed := t.TempDir()
	gitRun(t, seed, "init", "--quiet", "--bare", cache)
	gitRun(t, seed, "init", "--quiet", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "top.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hostname", filepath.Join(seed, "link")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, "add", ".")
	gitRun(t, seed, "commit", "--quiet", "-m", "first")
	gitRun(t, seed, "push", "--quiet", cache, "main")
	return New(&cfg, gitx.Git{}), p, gitRun(t, seed, "rev-parse", "HEAD")
}

func TestRender(t *testing.T) {
	t.Parallel()
	m, p, commit := setup(t, nil)
	ctx := t.Context()
	r, err := m.Get(ctx, p, commit)
	if err != nil || r.State != StateNone {
		t.Fatalf("before = %+v, %v", r, err)
	}
	if _, err := m.Start(ctx, p, commit); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	r, err = m.Get(ctx, p, commit)
	if err != nil || r.State != StateReady || !slices.Equal(r.Images, []string{"top.svg"}) || r.Built.IsZero() {
		t.Fatalf("after = %+v, %v", r, err)
	}
	if again, _ := m.Start(ctx, p, commit); again.State != StateReady {
		t.Fatalf("a second start = %+v", again)
	}
	path, ctype, err := m.Image(ctx, p, commit, "top.svg")
	if err != nil || ctype != "image/svg+xml" {
		t.Fatalf("image = %s %s %v", path, ctype, err)
	}
	if b, _ := os.ReadFile(path); string(b) != "<svg/>" { //nolint:gosec // G304: a path in the test folder.
		t.Fatalf("image holds %q", b)
	}
	// The link in the tree was a plain file with the target in it, so the builder did not read /etc/hostname.
	link, err := os.ReadFile(filepath.Join(filepath.Dir(path), "link.txt"))
	if err != nil || string(link) != "/etc/hostname" {
		t.Fatalf("link = %q, %v", link, err)
	}
	for _, name := range []string{"link.txt", "none.svg", "../top.svg"} {
		if _, _, err := m.Image(ctx, p, commit, name); !errors.Is(err, ErrNotFound) {
			t.Errorf("image %s: err = %v", name, err)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(gateway.ProjectDir(m.cfg.StateDir, p.Name), "cache", ".build")); len(entries) != 0 {
		t.Errorf("build folders left: %v", entries)
	}
}

func TestRenderRefuses(t *testing.T) {
	t.Parallel()
	m, p, commit := setup(t, nil)
	ctx := t.Context()
	for name, c := range map[string]struct {
		p      gateway.Project
		commit string
	}{
		"a short id":         {p, commit[:12]},
		"an unknown commit":  {p, strings.Repeat("a", 40)},
		"a kind with none":   {gateway.Project{Name: "x", Kind: "plain"}, commit},
		"an unknown project": {gateway.Project{Name: "x", Kind: "none"}, commit},
	} {
		if _, err := m.Start(ctx, c.p, c.commit); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: start err = %v", name, err)
		}
		if _, err := m.Get(ctx, c.p, c.commit); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: get err = %v", name, err)
		}
		if _, _, err := m.Image(ctx, c.p, c.commit, "top.svg"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: image err = %v", name, err)
		}
	}
}

func TestRenderFails(t *testing.T) {
	t.Parallel()
	m, p, commit := setup(t, map[string]string{"FAIL": "1"})
	ctx := t.Context()
	if _, err := m.Start(ctx, p, commit); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	r, err := m.Get(ctx, p, commit)
	if err != nil || r.State != StateFailed || !strings.Contains(r.Error, "the builder failed") {
		t.Fatalf("failed = %+v, %v", r, err)
	}
	// A failed render starts again.
	if r, _ := m.Start(ctx, p, commit); r.State != StateBuilding && r.State != StateFailed {
		t.Fatalf("restart = %+v", r)
	}
	m.Wait()
}
