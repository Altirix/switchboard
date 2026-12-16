package cache_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/cache"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

type env struct {
	cfg *gateway.Config
	m   *cache.Manager
	p   gateway.Project
}

// newEnv makes a gateway config whose builder is a shell script, with one sample, fw.bin.
func newEnv(t *testing.T, script, extra string) *env {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	cmd, err := json.Marshal([]string{"/bin/sh", "-c", script, "sh", "{sample}", "{out}", "{name}", "{sha256}"})
	if err != nil {
		t.Fatal(err)
	}
	path, err := json.Marshal(os.Getenv("PATH"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `","samples":{"maxFile":100,"quota":1000},
		"kinds":{"re":{"capabilities":["store","cache"],"projects":true,"server":{"command":["/bin/true"]},
			"cache":{"command":` + string(cmd) + `,"env":{"PATH":` + string(path) + `,"SAMPLE":"{sample}"},"version":"tool 1"` + extra + `}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := storecap.Open(&cfg).Put("app", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	return &env{cfg: &cfg, m: cache.Open(&cfg), p: gateway.Project{Name: "app", Kind: "re"}}
}

func (e *env) build(t *testing.T) cache.Entry {
	t.Helper()
	if _, err := e.m.Build(e.p, "fw.bin"); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	got, err := e.m.Entry(e.p, "fw.bin")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const good = `mkdir "$2/sub" && cat "$1" > "$2/sub/copy" && echo "$3 $4 $SAMPLE" > "$2/info"`

func TestBuildMakesAReadyEntry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, good, "")
	if got, err := e.m.Entry(e.p, "fw.bin"); err != nil || got.State != cache.StateNone || got.Profile != "default" {
		t.Fatalf("before = %+v, %v", got, err)
	}
	got := e.build(t)
	if got.State != cache.StateReady || got.Files != 2 || got.Bytes == 0 || got.Built.IsZero() {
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
	b, err := os.ReadFile(filepath.Join(got.Path, cache.ManifestFile))
	if err != nil || json.Unmarshal(b, &man) != nil || len(man.Files["sub/copy"]) != 64 || man.Version != "tool 1" {
		t.Errorf("manifest = %s, %v", b, err)
	}
	// A ready entry is not built again, and the build folder is gone.
	if again, err := e.m.Build(e.p, "fw.bin"); err != nil || again.State != cache.StateReady {
		t.Errorf("again = %+v, %v", again, err)
	}
	if left, _ := os.ReadDir(filepath.Join(e.cfg.StateDir, "projects", "app", "cache", ".build")); len(left) != 0 {
		t.Errorf("build folders left: %v", left)
	}
	if err := e.m.Purge(e.p, "fw.bin"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.m.Entry(e.p, "fw.bin"); got.State != cache.StateNone {
		t.Errorf("after purge = %+v", got)
	}
}

func TestFailedBuilds(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ script, extra, want string }{
		"exit":    {`echo broken >&2; exit 2`, "", "broken"},
		"link":    {`ln -s /etc/passwd "$2/l"`, "", "not a regular file"},
		"size":    {`echo 0123456789 > "$2/a"`, `,"maxBytes":5`, "more than 5 bytes"},
		"timeout": {`exec sleep 30`, `,"timeout":"200ms"`, "timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, c.script, c.extra)
			got := e.build(t)
			if got.State != cache.StateFailed || !strings.Contains(got.Error, c.want) {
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
	e := newEnv(t, `sleep 1; echo x > "$2/a"`, "")
	if got, err := e.m.Build(e.p, "fw.bin"); err != nil || got.State != cache.StateBuilding || got.Started.IsZero() {
		t.Fatalf("build = %+v, %v", got, err)
	}
	if got, _ := e.m.Build(e.p, "fw.bin"); got.State != cache.StateBuilding {
		t.Errorf("second build = %+v", got)
	}
	if err := e.m.Purge(e.p, "fw.bin"); !errors.Is(err, cache.ErrBuilding) {
		t.Errorf("purge = %v", err)
	}
	e.m.Wait()
	if got, _ := e.m.Entry(e.p, "fw.bin"); got.State != cache.StateReady {
		t.Fatalf("entry = %+v", got)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t, good, "")
	for _, f := range []func() error{
		func() error { _, err := e.m.Entry(e.p, "none.bin"); return err },
		func() error { _, err := e.m.Build(e.p, "none.bin"); return err },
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
	if _, err := cache.New(gateway.CapabilityEnv{Config: e.cfg, Kind: gateway.Kind{}}); err == nil {
		t.Error("New without cache config")
	}
}
