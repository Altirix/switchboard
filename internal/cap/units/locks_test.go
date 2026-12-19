package units

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/units"
)

func TestTheRunnerLocksOtherUnits(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, false, true)
	a := e.open()
	work := e.workdir(a)
	unit := runner.SessionUnit(a)
	b, err := os.ReadFile(filepath.Join(e.fake, unit+".args")) //nolint:gosec // G304: the test's own folder.
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(b), "\n")
	for _, board := range []string{"main", "io"} {
		if !slices.Contains(args, "--property=ReadOnlyPaths=-"+filepath.Join(work, "boards", board)) {
			t.Errorf("boards/%s is not locked at the start: %v", board, args)
		}
	}
	binds := func() []string {
		b, err := os.ReadFile(filepath.Join(e.fake, unit+".binds")) //nolint:gosec // G304: the test's own folder.
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Fields(strings.ReplaceAll(string(b), "bind ", "|"))
	}
	main := filepath.Join(work, "boards", "main")
	// A claim on touch opens the unit before the call reaches the server.
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	if got := binds(); !slices.Equal(got, []string{"|--", unit, main, main}) {
		t.Fatalf("binds after the claim = %v", got)
	}
	// A release locks it again at the next call.
	e.mcp.OK("app", a, "release_unit", `{"unit":"board:main"}`)
	e.mcp.OK("app", a, "whoami", `{}`)
	if got := binds(); !slices.Equal(got[4:], []string{"|--read-only", "--", unit, main, main}) {
		t.Fatalf("binds after the release = %v", got)
	}
	// So does a claim that the owner breaks.
	e.mcp.OK("app", a, "write", `{"path":"boards/main/b.txt","content":"y"}`)
	if _, err := e.cap.m.Break(t.Context(), "app", "board:main", a); err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", a, "whoami", `{}`)
	if got := binds(); len(got) != 18 || got[13] != "|--read-only" {
		t.Fatalf("binds after the break = %v", got)
	}
}

func TestLockBinds(t *testing.T) {
	t.Parallel()
	list := []units.Unit{{ID: "a", Paths: []string{"x/", "shared/"}}, {ID: "b", Paths: []string{"y/", "shared/"}}, {ID: "c", Paths: []string{"z"}}}
	if got := lockBinds(list, map[string]bool{"a": true}); !maps.Equal(got, binds{"y/": false, "z": false}) {
		t.Errorf("lockBinds = %v", got)
	}
	// A sheet that the session holds inside a board that it does not hold opens inside the read-only board.
	nested := []units.Unit{{ID: "board", Paths: []string{"b/"}}, {ID: "sheet", Paths: []string{"b/s.sch"}}}
	got := lockBinds(nested, map[string]bool{"sheet": true})
	if !maps.Equal(got, binds{"b/": false, "b/s.sch": true}) || !got.writable("b/s.sch") || got.writable("b/x") {
		t.Errorf("nested lockBinds = %v", got)
	}
}

func TestAOneLetterEntryDecidesItsPath(t *testing.T) {
	t.Parallel()

	if (binds{"a": false}).writable("a") {
		t.Error("a read-only entry of one letter is writable")
	}
}

func TestPlanBindsAFolderBeforeTheUnitsInIt(t *testing.T) {
	t.Parallel()
	nested := []units.Unit{{ID: "board", Paths: []string{"b/"}}, {ID: "sheet", Paths: []string{"b/s.sch"}}}
	start := lockBinds(nested, nil)

	// The session claims the sheet, then the board, then lets the board go.
	claimSheet := plan(start, lockBinds(nested, map[string]bool{"sheet": true}))
	claimBoard := plan(lockBinds(nested, map[string]bool{"sheet": true}), lockBinds(nested, map[string]bool{"sheet": true, "board": true}))
	releaseBoard := plan(binds{"b/": true}, lockBinds(nested, map[string]bool{"sheet": true}))

	if !slices.Equal(claimSheet, []step{{"b/s.sch", true}}) {
		t.Errorf("claim of the sheet = %v", claimSheet)
	}
	if !slices.Equal(claimBoard, []step{{"b/", true}}) {
		t.Errorf("claim of the board = %v", claimBoard)
	}
	if !slices.Equal(releaseBoard, []step{{"b/", false}, {"b/s.sch", true}}) {
		t.Errorf("release of the board = %v", releaseBoard)
	}
}
