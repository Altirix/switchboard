package render

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/build"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/testcmd"
)

// TestMain runs the tests, or the render command of the tests: docs/testing.md, rule 5.6.
func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Commands{"render": func(args []string) int {
		if err := fakeRender(args[0], args[1]); err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			return 1
		}
		return 0
	}})
	os.Exit(m.Run())
}

// fakeRender is the render command of the tests. It copies the SVG files of the tree src to out, and writes a log
// that is not an image. The tree's link is a plain file, so its content is the link's target. It fails when FAIL is
// set.
func fakeRender(src, out string) error {
	svgs, err := filepath.Glob(filepath.Join(src, "*.svg"))
	if err != nil {
		return err
	}
	for _, f := range append(svgs, filepath.Join(src, "link")) {
		b, err := os.ReadFile(f) //nolint:gosec // G304: a path in the test's render folder.
		if err != nil {
			return err
		}
		name := filepath.Base(f)
		if name == "link" {
			name = "link.txt"
		}
		if err := os.WriteFile(filepath.Join(out, name), b, 0o600); err != nil { //nolint:gosec // G703: the test's own render folder.
			return err
		}
	}
	if os.Getenv("FAIL") != "" {
		return errors.New("render failed")
	}
	return nil
}

// setup gives a manager with a project "board" of a kind with a render view, and the commit of its cache's main.
func setup(t *testing.T, env map[string]string) (*Manager, gateway.Project, string) {
	t.Helper()
	state := t.TempDir()
	cfg := gateway.Config{StateDir: state, Kinds: map[string]gateway.Kind{
		"cad": {View: &gateway.ViewConfig{
			Type: gateway.ViewRender, Command: testcmd.Command(t, "render", "{src}", "{out}"),
			Env: env, Timeout: conf.Duration(30e9), MaxBytes: 1 << 20,
		}},
		"plain": {},
	}}
	p := gateway.Project{Name: "board", Kind: "cad"}
	cache := workspace.CacheDir(gateway.ProjectDir(state, p.Name))
	seed := t.TempDir()
	gittest.Run(t, seed, "init", "--quiet", "--bare", cache)
	gittest.Run(t, seed, "init", "--quiet", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "top.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hostname", filepath.Join(seed, "link")); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", ".")
	gittest.Run(t, seed, "commit", "--quiet", "-m", "first")
	gittest.Run(t, seed, "push", "--quiet", cache, "main")
	return New(&cfg, gitx.Git{}, nil), p, gittest.Run(t, seed, "rev-parse", "HEAD")
}

func TestRender(t *testing.T) {
	t.Parallel()
	m, p, commit := setup(t, nil)
	ctx := t.Context()
	r, err := m.Get(ctx, p, commit)
	if err != nil || r.State != build.StateNone {
		t.Fatalf("before = %+v, %v", r, err)
	}
	if _, err := m.Start(ctx, p, commit); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	r, err = m.Get(ctx, p, commit)
	if err != nil || r.State != build.StateReady || !slices.Equal(r.Images, []string{"top.svg"}) || r.Built.IsZero() {
		t.Fatalf("after = %+v, %v", r, err)
	}
	if again, _ := m.Start(ctx, p, commit); again.State != build.StateReady {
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
	if err != nil || r.State != build.StateFailed || !strings.Contains(r.Error, "the builder failed") {
		t.Fatalf("failed = %+v, %v", r, err)
	}
	// A failed render starts again.
	if r, _ := m.Start(ctx, p, commit); r.State != build.StateBuilding && r.State != build.StateFailed {
		t.Fatalf("restart = %+v", r)
	}
	m.Wait()
}
