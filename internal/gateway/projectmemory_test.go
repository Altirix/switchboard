package gateway

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
)

// memoryEnv is a gateway with the runner, a kind "code" with projects, and a memory cap of 1G for each kind.
func memoryEnv(t *testing.T) (e *env, fake string) {
	t.Helper()
	e = newEnv(t, func(c *Config, _ *Options) {
		c.StateDir = shortDir(t)
		k := c.Kinds["p"]
		k.Projects = true
		c.Kinds["code"] = k
		capped := remote.Kind{User: "switchboard-server", MemoryMax: "1G"}
		fake = withRunnerKinds(t, c, map[string]remote.Kind{"p": capped, "code": capped})
	})
	return e, fake
}

// sessionMemory opens a session of the project app, makes one call so that its unit starts, and gives the
// MemoryMax property of the unit.
func sessionMemory(t *testing.T, e *env, fake string) string {
	t.Helper()
	q := e.inApp()
	sid := q.open()
	q.tool(sid, "whoami")
	args := readFile(t, filepath.Join(fake, runner.SessionUnit(sid)+".args"))
	for f := range strings.FieldsSeq(args) {
		if v, ok := strings.CutPrefix(f, "--property=MemoryMax="); ok {
			return v
		}
	}
	return ""
}

func TestAProjectsMemoryPerSessionReachesItsSessionsUnit(t *testing.T) {
	t.Parallel()
	// Arrange
	e, fake := memoryEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", MemoryMax: 256 << 20})

	// Act
	got := sessionMemory(t, e, fake)

	// Assert
	if got != "268435456" {
		t.Errorf("MemoryMax of the session's unit = %q, want 268435456", got)
	}
}

func TestAProjectWithNoMemoryPerSessionTakesTheKindsLimit(t *testing.T) {
	t.Parallel()
	// Arrange
	e, fake := memoryEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})

	// Act
	got := sessionMemory(t, e, fake)

	// Assert
	if got != "1073741824" {
		t.Errorf("MemoryMax of the session's unit = %q, want the cap 1073741824", got)
	}
}

func TestTheOwnersLowerKindLimitWinsOverAProjectsMemory(t *testing.T) {
	t.Parallel()
	// Arrange
	e, fake := memoryEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", MemoryMax: 768 << 20})
	_, err := e.srv.SetKindLimits(t.Context(), "code", runner.Limits{MemoryMax: 512 << 20})
	must(t, err)

	// Act
	got := sessionMemory(t, e, fake)

	// Assert
	if got != "536870912" {
		t.Errorf("MemoryMax of the session's unit = %q, want the kind's 536870912", got)
	}
}

func TestMemoryPerSessionIsRefused(t *testing.T) {
	t.Parallel()
	// Arrange
	withRunner, _ := memoryEnv(t)
	bare := projectEnv(t)

	for name, c := range map[string]struct {
		e    *env
		mem  int64
		want string
	}{
		"below 0":        {withRunner, -1, "below 0"},
		"over the cap":   {withRunner, 2 << 30, "memoryMax"},
		"with no runner": {bare, 1 << 30, "needs the runner"},
	} {
		// Act
		_, err := c.e.srv.AddProject(t.Context(), Project{Name: "app", Kind: "code", MemoryMax: c.mem})

		// Assert
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one with %q", name, err, c.want)
		}
	}
}

func TestAChangedMemoryPerSessionIsNamedAndKept(t *testing.T) {
	t.Parallel()
	// Arrange
	e, _ := memoryEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})

	// Act
	got, changed, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{MemoryMax: ptr(int64(512 << 20))})

	// Assert
	must(t, err)
	if got.MemoryMax != 512<<20 || !slices.Equal(changed, []string{FieldMemoryMax}) {
		t.Errorf("UpdateProject = %d, %v", got.MemoryMax, changed)
	}
	if after := mustNew(t, e.cfg, Options{}).project("app"); after.MemoryMax != 512<<20 {
		t.Errorf("after a restart MemoryMax = %d", after.MemoryMax)
	}
}
