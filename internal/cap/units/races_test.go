package units

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/remote/remotetest"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/units"
)

// These tests hold what happens when two calls run at once, or when a step fails halfway.

// gitWithoutBlobs is a git that cannot read a blob, as when the request ends in the middle of the read.
func gitWithoutBlobs(args []string) int {
	git, err := exec.LookPath("git")
	if err != nil || slices.Contains(args, "blob") {
		return 128
	}
	cmd := guard.Detached(os.Environ(), git, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	_ = cmd.Run()
	return cmd.ProcessState.ExitCode()
}

var app = gateway.Project{Name: "app", Kind: "eda", BaseBranch: "main"}

func ids(list []units.Unit) []string {
	var out []string
	for _, u := range list {
		out = append(out, u.ID)
	}
	return out
}

// pushPlan puts a plan on the base branch of the project's remote.
func (e *env) pushPlan(content string) {
	t := e.mcp.T
	t.Helper()
	dir := t.TempDir()
	gittest.Run(t, dir, "clone", "--quiet", e.srv.Projects()[0].Repo, "c")
	c := filepath.Join(dir, "c")
	if err := os.MkdirAll(filepath.Join(c, ".sessions"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c, units.PlanFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, c, "add", "-A")
	gittest.Run(t, c, "commit", "--quiet", "-m", "plan")
	gittest.Run(t, c, "push", "--quiet", "origin", "HEAD:main")
}

func TestAFailedReadOfThePlanIsNotKept(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.pushPlan(`{"units":[{"id":"sheet:power","paths":["boards/main/power.kicad_sch"]}]}`)
	e.open()
	m := manager(e, time.Now())
	broken := filepath.Join(t.TempDir(), "git-without-blobs")
	testcmd.Link(t, broken)
	m.git = gitx.Git{Path: broken}

	_, err := m.Units(t.Context(), app)
	m.git = gitx.Git{}
	list, again := m.Units(t.Context(), app)

	if err == nil {
		t.Error("the units without the plan were given as all units, so the gate would not deny the plan's paths")
	}
	if again != nil || !slices.Contains(ids(list), "sheet:power") {
		t.Errorf("after git works again = %v, %v", ids(list), again)
	}
}

func TestEachCallerGetsAListOfItsOwn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.pushPlan(`{"units":[{"id":"sheet:power","paths":["boards/main/power.kicad_sch"]}]}`)
	e.open()
	first, err := e.cap.m.Units(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	want := ids(first)
	_, _, err = e.cap.m.store.Put("app", "other.bin", "owner", strings.NewReader("other"))
	if err := errors.Join(err, e.cap.m.store.Delete("app", "fw.bin")); err != nil {
		t.Fatal(err)
	}

	if _, err := e.cap.m.Units(t.Context(), app); err != nil {
		t.Fatal(err)
	}

	if got := ids(first); !slices.Equal(got, want) {
		t.Errorf("a second call changed the first list from %v to %v", want, got)
	}
}

func TestAProjectOfAnotherKindHasTheUnitsOfItsKind(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.open()
	if list, err := e.cap.m.Units(t.Context(), app); err != nil || !slices.Contains(ids(list), "board:main") {
		t.Fatalf("units = %v, %v", ids(list), err)
	}
	e.cap.m.cfg.Kinds["docs"] = gateway.Kind{Units: &gateway.UnitsConfig{Discover: []units.Rule{{Match: "README", ID: "readme", Paths: []string{"README"}}}}}

	// The owner removes the project and adds it again with another kind and the same repo.
	list, err := e.cap.m.Units(t.Context(), gateway.Project{Name: "app", Kind: "docs", BaseBranch: "main"})

	if err != nil || !slices.Equal(ids(list), []string{"readme"}) {
		t.Errorf("units of the new kind = %v, %v", ids(list), err)
	}
}

func TestACallThatIsRefusedClaimsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()

	e.refused(a, "write", `{"path":["boards/main/a","boards/io/b"]}`, "hold more than 1 units, the most it may")

	if held, err := e.cap.m.Claims(t.Context(), "app"); err != nil || len(held) != 0 {
		t.Errorf("claims after a refused call = %+v, %v", held, err)
	}
}

func TestASessionThatEndedClaimsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	s, ok := e.srv.LiveSession("app", a)
	if !ok {
		t.Fatal("the session is not live")
	}
	e.mcp.End("app", a)

	// A claim_unit that ran while the session ended reaches the table after the session freed its units.
	_, err := e.cap.claim(t.Context(), s, []byte(`{"unit":"board:main"}`))

	if held, readErr := e.cap.m.Claims(t.Context(), "app"); err == nil || readErr != nil || len(held) != 0 {
		t.Errorf("claim = %v; claims that nobody frees = %+v, %v", err, held, readErr)
	}
}

// A claim can come while the session's first server starts, after the runner got the paths to lock. The unit must
// open at the next call.
func TestAClaimDuringTheStartOfTheServerOpensItsUnitLater(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, false, true)
	e.open() // makes the project's cache, so that it has units
	a := e.mcp.Open("app", "")
	s, ok := e.srv.LiveSession("app", a)
	if !ok {
		t.Fatal("the session is not live")
	}
	if locked := e.cap.Locked(t.Context(), s); !slices.Contains(locked, "boards/main/") {
		t.Fatalf("locked at the start = %v", locked)
	}
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`)

	err := e.cap.CheckCall(t.Context(), s, "whoami", nil)

	v, _ := e.cap.servers.Load(a)
	if srv := v.(*server); err != nil || srv.have.writable("boards/main/x") {
		t.Errorf("the gateway counts boards/main/ as open, but no bind ran: %v, %v", srv.have, err)
	}
}

// The server of a session must not swap a file for a link while git reads it.
func TestASaveStopsTheServerWhileGitReadsTheFiles(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, false, true)
	sid := e.open()
	e.mcp.OK("app", sid, "write", `{"path":"boards/io/x.txt","content":"x"}`)

	out := e.mcp.OK("app", sid, "workspace_save", `{"message":"a board"}`)

	files, err := filepath.Glob(filepath.Join(e.fake, "switchboard-*.service.freezer"))
	if err != nil || len(files) != 1 || !strings.Contains(out, "Saved") {
		t.Fatalf("save = %q; the units that stopped are %v, %v", out, files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil || strings.Join(strings.Fields(string(b)), " ") != "freeze thaw" {
		t.Errorf("the server's unit got %q, %v", b, err)
	}
}

// An agent can restart the server while another call opens and locks units. A request that starts the next server must
// not wait for that call while the call waits for the start: the session would hang, and the gateway could not stop.
func TestARestartDuringTheBindsOfACallDoesNotHangTheSession(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, false, true)
	sid := e.open()
	e.mcp.OK("app", sid, "claim_unit", `{"unit":"board:main"}`)
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.mcp.OK("app", sid, "release_unit", `{"unit":"board:main"}`)
	e.mcp.OK("app", sid, "claim_unit", `{"unit":"board:io"}`)
	binds := filepath.Join(e.fake, runner.SessionUnit(sid)+".binds")
	before, err := os.Stat(binds)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(binds+"-wait", 0o600); err != nil {
		t.Fatal(err)
	}
	// The pipe is open for both ends, so a bind that reads it waits until this one closes.
	hold, err := os.OpenFile(filepath.Clean(binds+"-wait"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 2)
	post := func(bodies ...string) {
		for _, b := range bodies {
			e.mcp.Post("app", "", sid, b)
		}
		done <- struct{}{}
	}

	// This call makes two binds: it locks boards/main/ and opens boards/io/. The first one waits.
	go post(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`)
	remotetest.Wait(t, "the first bind", func() bool {
		now, err := os.Stat(binds)
		return err == nil && now.Size() > before.Size()
	})
	go post(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"workspace_restart","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"resources/list"}`)
	time.AfterFunc(300*time.Millisecond, func() { _, _ = os.Remove(binds+"-wait"), hold.Close() })

	for range 2 {
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the session hangs")
		}
	}
	e.mcp.OK("app", sid, "whoami", `{}`)
}

// A bind that fails refuses the call, and the next call tries it again: the claim must not count as open before.
func TestABindThatFailsIsTriedAgain(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, false, true)
	sid := e.open()
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.mcp.OK("app", sid, "claim_unit", `{"unit":"board:main"}`)
	// The fake systemctl cannot record a bind, so it fails.
	binds := filepath.Join(e.fake, runner.SessionUnit(sid)+".binds")
	if err := os.Mkdir(binds, 0o700); err != nil {
		t.Fatal(err)
	}

	got, refused := e.mcp.Call("app", sid, "whoami", `{}`)

	if !refused || !strings.Contains(got, "could not bind boards/main") {
		t.Errorf("a call after a failed bind = %q, %v", got, refused)
	}
	if err := os.Remove(binds); err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", sid, "whoami", `{}`)
	if n, err := os.Stat(binds); err != nil || n.Size() == 0 {
		t.Errorf("the next call made no bind: %v", err)
	}
}
