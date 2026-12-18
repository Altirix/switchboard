package portal

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/units"
)

// pushPlan writes a plan of units on the base branch of a project's cache, as the lead's merge would.
func pushPlan(t *testing.T, e *env, project, plan string) {
	t.Helper()
	cache := workspace.CacheDir(filepath.Join(e.state, "projects", project))
	dir := t.TempDir()
	gittest.Run(t, dir, "clone", "--quiet", cache, "c")
	c := filepath.Join(dir, "c")
	if err := os.MkdirAll(filepath.Join(c, ".sessions"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c, units.PlanFile), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, c, "add", "-A")
	gittest.Run(t, c, "commit", "--quiet", "-m", "plan")
	gittest.Run(t, c, "push", "--quiet", "origin", "HEAD:main")
}

func TestTheUnitsPageSaysWhatEachUnitDependsOn(t *testing.T) {
	t.Parallel()
	// Arrange: a first call makes the project's cache.
	e := newEnv(t)
	e.addProject("hw", "eda")
	sid := e.mcp.Open("hw", "")
	e.mcp.OK("hw", sid, "whoami", `{}`)
	pushPlan(t, e, "hw", `{"units":[{"id":"board:io","paths":["boards/io/"],"requires":["iface:a","iface:b"]},{"id":"sheet:power","paths":["power/"]}]}`)

	// Act
	body := e.get("/local/units?project=hw", http.StatusOK)

	// Assert
	contains(t, body, `<th scope="col">Depends on</th>`, `<td data-label="Depends on" class="mono">iface:a, iface:b</td>`, `<td data-label="Depends on" class="mono">-</td>`)
}
