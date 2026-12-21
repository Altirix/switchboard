package cache_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Altirix/switchboard/internal/build"
	"github.com/Altirix/switchboard/internal/cap/cache"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
	"github.com/Altirix/switchboard/internal/testcmd"
)

// builders are the builders of these tests. The test binary runs them: docs/testing.md, rule 5.6.
var builders = testcmd.Commands{
	// copy SAMPLE OUT NAME SHA256 copies the sample to OUT/sub/copy, and writes "NAME SHA256 $SAMPLE" to OUT/info.
	"copy": func(args []string) int {
		sample, out := args[0], args[1]
		b, err := os.ReadFile(sample) //nolint:gosec // G304: the sample of the test.
		if err == nil {
			err = os.Mkdir(filepath.Join(out, "sub"), 0o700)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(out, "sub", "copy"), b, 0o600) //nolint:gosec // G703: the test's own folder.
		}
		if err == nil {
			info := args[2] + " " + args[3] + " " + os.Getenv("SAMPLE") + "\n"
			err = os.WriteFile(filepath.Join(out, "info"), []byte(info), 0o600) //nolint:gosec // G703: the test's own folder.
		}
		return exitCode(err)
	},
	// link OUT makes OUT/l, a link to /etc/passwd.
	"link": func(args []string) int { return exitCode(os.Symlink("/etc/passwd", filepath.Join(args[0], "l"))) },
	// release FIFO OUT reads FIFO to its end, then writes OUT/a. The build runs until the test closes the FIFO.
	"release": func(args []string) int {
		_, err := os.ReadFile(args[0])
		if err == nil {
			err = os.WriteFile(filepath.Join(args[1], "a"), []byte("x\n"), 0o600)
		}
		return exitCode(err)
	},
}

func exitCode(err error) int {
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		return 1
	}
	return 0
}

type env struct {
	cfg *gateway.Config
	m   *cache.Manager
	p   gateway.Project
	// samples is the sample store of m.
	samples *store.Store
}

// newEnv makes a gateway config whose builder is command, with one sample, fw.bin.
func newEnv(t *testing.T, command []string, extra string) *env {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	cmd, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `","samples":{"maxFile":100,"quota":1000},
		"kinds":{"re":{"capabilities":["store","cache"],"projects":true,"server":{"command":["/bin/true"]},
			"cache":{"command":` + string(cmd) + `,"env":{"SAMPLE":"{sample}"},"version":"tool 1"` + extra + `}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	samples := storecap.NewStore(&cfg, nil)
	if _, _, err := samples.Put("app", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	return &env{cfg: &cfg, m: cache.NewManager(&cfg, samples), samples: samples, p: gateway.Project{Name: "app", Kind: "re"}}
}

func (e *env) build(t *testing.T) cache.Entry {
	t.Helper()
	if _, err := e.m.Build(e.p, "fw.bin", nil); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	got, err := e.m.Entry(e.p, "fw.bin")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// good is a builder that works: see "copy" in builders.
func good(t *testing.T) []string {
	t.Helper()
	return testcmd.Command(t, "copy", "{sample}", "{out}", "{name}", "{sha256}")
}

func TestBuildMakesAReadyEntry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, good(t), "")
	if got, err := e.m.Entry(e.p, "fw.bin"); err != nil || got.State != build.StateNone || got.Profile != "default" {
		t.Fatalf("before = %+v, %v", got, err)
	}
	got := e.build(t)
	if got.State != build.StateReady || got.Files != 2 || got.Bytes == 0 || got.Built.IsZero() {
		t.Fatalf("entry = %+v", got)
	}
	if !strings.HasPrefix(got.Path, filepath.Join(e.cfg.StateDir, "projects", "app", "cache", got.SHA256, "default-")) {
		t.Errorf("path = %s", got.Path)
	}
	if b, err := os.ReadFile(filepath.Join(got.Path, "sub", "copy")); err != nil || string(b) != "firmware" {
		t.Errorf("copy = %q, %v", b, err)
	}
	info, err := os.ReadFile(filepath.Join(got.Path, "info"))
	if err != nil || !strings.HasPrefix(string(info), "fw.bin "+got.SHA256+" /") {
		t.Errorf("info = %q, %v", info, err)
	}
	var man cache.Manifest
	b, err := os.ReadFile(filepath.Join(got.Path, build.ManifestFile))
	if err != nil || json.Unmarshal(b, &man) != nil || len(man.Files["sub/copy"]) != 64 || man.Version != "tool 1" {
		t.Errorf("manifest = %s, %v", b, err)
	}
	// A ready entry is not built again, and the build folder is gone.
	if again, err := e.m.Build(e.p, "fw.bin", nil); err != nil || again.State != build.StateReady {
		t.Errorf("again = %+v, %v", again, err)
	}
	if left, _ := os.ReadDir(filepath.Join(e.cfg.StateDir, "projects", "app", "cache", ".build")); len(left) != 0 {
		t.Errorf("build folders left: %v", left)
	}
	if err := e.m.Purge(e.p, "fw.bin"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.m.Entry(e.p, "fw.bin"); got.State != build.StateNone {
		t.Errorf("after purge = %+v", got)
	}
}

func TestFailedBuilds(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		command     []string
		extra, want string
	}{
		"exit":    {testcmd.Command(t, "exit", "2", "broken"), "", "broken"},
		"link":    {testcmd.Command(t, "link", "{out}"), "", "not a regular file"},
		"size":    {testcmd.Command(t, "write", "{out}/a", "0123456789\n"), `,"maxBytes":5`, "more than 5 bytes"},
		"timeout": {testcmd.Command(t, "wait"), `,"timeout":"200ms"`, "timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, c.command, c.extra)
			got := e.build(t)
			if got.State != build.StateFailed || !strings.Contains(got.Error, c.want) {
				t.Fatalf("entry = %+v", got)
			}
			if _, err := os.Stat(filepath.Join(e.cfg.StateDir, "projects", "app", "cache", got.SHA256)); !os.IsNotExist(err) {
				t.Errorf("a failed build left an entry: %v", err)
			}
		})
	}
}

func TestPurgeWaitsForTheBuild(t *testing.T) {
	t.Parallel()
	fifo := filepath.Join(t.TempDir(), "release")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, testcmd.Command(t, "release", fifo, "{out}"), "")
	if got, err := e.m.Build(e.p, "fw.bin", nil); err != nil || got.State != build.StateBuilding || got.Started.IsZero() {
		t.Fatalf("build = %+v, %v", got, err)
	}
	if got, _ := e.m.Build(e.p, "fw.bin", nil); got.State != build.StateBuilding {
		t.Errorf("second build = %+v", got)
	}
	if err := e.m.Purge(e.p, "fw.bin"); !errors.Is(err, cache.ErrBuilding) {
		t.Errorf("purge = %v", err)
	}
	release, err := os.OpenFile(fifo, os.O_WRONLY, 0) //nolint:gosec // G304: the test's own pipe.
	if err != nil {
		t.Fatal(err)
	}
	_ = release.Close()
	e.m.Wait()
	if got, _ := e.m.Entry(e.p, "fw.bin"); got.State != build.StateReady {
		t.Fatalf("entry = %+v", got)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t, good(t), "")
	for _, f := range []func() error{
		func() error { _, err := e.m.Entry(e.p, "none.bin"); return err },
		func() error { _, err := e.m.Build(e.p, "none.bin", nil); return err },
		func() error { return e.m.Purge(e.p, "none.bin") },
	} {
		if err := f(); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("err = %v", err)
		}
	}
	other := gateway.Project{Name: "app", Kind: "none"}
	if _, err := e.m.Entry(other, "fw.bin"); err == nil || !strings.Contains(err.Error(), "has no cache") {
		t.Errorf("no cache: %v", err)
	}
	if _, err := cache.New(e.m)(gateway.CapabilityEnv{Config: e.cfg, Kind: gateway.Kind{}}); err == nil {
		t.Error("New without cache config")
	}
}
