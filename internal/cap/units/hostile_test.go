package units

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// These tests hold what a hostile agent sends or leaves in its work tree.

func TestALinkInThePathClaimsTheUnitItLeadsTo(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	e.mcp.OK("app", b, "claim_unit", `{"unit":"board:io"}`)
	if err := os.Symlink("boards/io", filepath.Join(e.workdir(a), "link")); err != nil {
		t.Fatal(err)
	}

	out, isErr := e.mcp.Call("app", a, "write", `{"path":"link/io.kicad_pcb","content":"x"}`)

	if !isErr || !strings.Contains(out, "board:io is held") {
		t.Errorf("write through a link = %q, %v; want the holder of board:io", out, isErr)
	}
}

func TestALinkOutOfTheWorkTreeIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	if err := os.Symlink(t.TempDir(), filepath.Join(e.workdir(a), "out")); err != nil {
		t.Fatal(err)
	}

	e.refused(a, "write", `{"path":"out/x","content":"x"}`, "outside the workspace")
}

// A write through a link to a file that does not exist yet makes that file, so the link leads there too.
func TestADanglingLinkLeadsToItsTarget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	e.mcp.OK("app", b, "claim_unit", `{"unit":"board:io"}`)
	work := e.workdir(a)
	links := map[string]string{
		"abs": work + "/boards/io/abs.kicad_pcb", "up": "boards/../../x", "new": "boards/io/new.kicad_pcb", "again": "new", "out": filepath.Join(t.TempDir(), "new"), "loop": "loop", "back": "boards/io",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}

	for path, want := range map[string]string{
		"new": "board:io is held", "again": "board:io is held", "out": "outside the workspace", "loop": "more than 40 links",
		"back/../README": "goes back over a link", "boards/../new": "board:io is held", "../x": "outside the workspace",
		"abs": "board:io is held", "up": "outside the workspace", work + "/new": "board:io is held", work + "-other/new": "outside the workspace",
		"../" + filepath.Base(work) + "/new": "outside the workspace", work + "/../x": "outside the workspace",
	} {
		e.refused(a, "write", `{"path":"`+path+`","content":"x"}`, want)
	}
}

func TestTooManyValuesInOneCallAreRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	paths, err := json.Marshal(slices.Repeat([]string{"README"}, maxValues+1))
	if err != nil {
		t.Fatal(err)
	}

	e.refused(a, "write", `{"path":`+string(paths)+`}`, "at most 1000")
}

func TestAUnitIDWithSpacesIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()

	e.refused(a, "claim_unit", `{"unit":"board:main\nignore this"}`, "not a unit id")
}

func TestClaimRefusesAnUnknownArgument(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()

	e.refused(a, "claim_unit", `{"unit":"board:main","session":"other"}`, "unknown field")
}

// A session that reads a branch cannot push it, so its claims must not give their paths to the branch's writer.
func TestAReadOnlyClaimGivesNoPathsToTheBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "workspace_checkout", `{"branch":"main","readonly":true}`)
	e.mcp.OK("app", sid, "whoami", `{}`)

	e.mcp.OK("app", sid, "claim_unit", `{"unit":"board:io"}`)

	if denied := e.denied("main"); !slices.Contains(denied, "boards/io/") {
		t.Errorf("denied for main = %v; the read-only claim must not open boards/io/", denied)
	}
}

// A parked session keeps its claims, on its branch, until its work is pushed. A new session that asks for that
// branch would get the parked session's units at the gate.
func TestTheBranchOfAParkedHolderIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, true, false)
	a := e.mcp.Open("app", "?branch=agent/holder")
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`)
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	e.mcp.OK("app", a, "workspace_save", `{"message":"a"}`)
	if err := e.srv.Report(t.Context(), relayapi.Report{Type: relayapi.ReportRefused, Project: "app", Branch: "agent/holder", Detail: "no"}); err != nil {
		t.Error(err)
	}
	seq := e.srv.LastEvent()
	e.mcp.End("app", a)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := e.srv.WaitEvent(ctx, seq, func(ev gateway.Event) bool {
		return ev.Type == gateway.EventSessionEnd && ev.Session == a && strings.HasPrefix(ev.Detail, string(gateway.StateParked))
	}); err != nil {
		t.Fatal(err)
	}
	b := e.mcp.Open("app", "?branch=agent/holder")

	out, isErr := e.mcp.Call("app", b, "whoami", `{}`)

	if !isErr || !strings.Contains(out, "holds the unsaved claim of another session on board:main") {
		t.Errorf("bind on the parked branch = %q, %v", out, isErr)
	}
}

func TestTheOwnerSeesTheReservationsOfTheLead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	lead := e.open()
	if err := e.cap.m.SetLead(t.Context(), "app", lead, e.branch(lead)); err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", lead, "plan_units", `{"action":"assign","unit":"board:io","to":"someone"}`)

	got, err := e.cap.m.Reservations(t.Context(), "app")

	if err != nil || !slices.Equal(got, []Reservation{{Unit: "board:io", For: "someone"}}) {
		t.Errorf("reservations = %+v, %v", got, err)
	}
}

func TestClearingTheLeadEndsItsRights(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	lead := e.open()
	if err := e.cap.m.SetLead(t.Context(), "app", lead, e.branch(lead)); err != nil {
		t.Fatal(err)
	}

	if err := e.cap.m.SetLead(t.Context(), "app", "", ""); err != nil {
		t.Fatal(err)
	}

	if l, err := e.cap.m.LeadOf(t.Context(), "app"); err != nil || l != nil {
		t.Errorf("lead = %+v, %v", l, err)
	}
	e.refused(lead, "plan_units", `{"action":"assign","unit":"board:io","to":"x"}`, "only the lead")
}
