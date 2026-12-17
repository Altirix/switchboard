package units

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gittest"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/testmcp"
	"github.com/Altirix/switchboard/internal/units"
)

func (e *env) branch(sid string) string {
	return e.mcp.Status("app", sid, "workspace")["branch"].(string)
}

func (e *env) workdir(sid string) string {
	var who testmcp.Whoami
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "whoami", `{}`)), &who); err != nil {
		e.mcp.T.Fatal(err)
	}
	return who.Dir
}

func TestLeadPlansUnits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	lead, worker := e.open(), e.open()
	e.refused(lead, "plan_units", `{"action":"assign","unit":"board:io","to":"x"}`, "only the lead may change the plan")
	if err := e.cap.m.SetLead("app", lead, e.branch(lead)); err != nil {
		t.Fatal(err)
	}
	e.refused(worker, "plan_units", `{"action":"create","unit":"x","paths":["x"]}`, "only the lead")

	e.mcp.OK("app", lead, "plan_units", `{"action":"create","unit":"sheet:power","paths":["boards/main/power.kicad_sch"],"requires":["iface:a"]}`)
	out := e.mcp.OK("app", lead, "plan_units", `{"action":"set_requires","unit":"board:io","requires":["libs"]}`)
	if !strings.Contains(out, "Wrote .sessions/units.json with 2 units. Save, then merge your branch into main") {
		t.Errorf("plan_units = %q", out)
	}
	b, err := os.ReadFile(filepath.Join(e.workdir(lead), units.PlanFile))
	if err != nil {
		t.Fatal(err)
	}
	p, err := units.ParsePlan(b)
	if err != nil || len(p.Units) != 2 || p.Units[1].ID != "board:io" || !slices.Equal(p.Units[1].Requires, []string{"libs"}) {
		t.Errorf("plan = %+v, %v", p, err)
	}
	e.mcp.OK("app", lead, "plan_units", `{"action":"create","unit":"sheet:power","paths":["boards/main/p.kicad_sch"]}`)
	e.mcp.OK("app", lead, "plan_units", `{"action":"remove","unit":"sheet:power"}`)
	e.refused(lead, "plan_units", `{"action":"remove","unit":"board:main"}`, "board:main is not in the plan")
	e.refused(lead, "plan_units", `{"action":"set_requires","unit":"sample:fw.bin","requires":["x"]}`, "not a unit that the plan can hold")
	e.refused(lead, "plan_units", `{"action":"create","unit":"x","paths":["../x"]}`, "not a clean relative path")
	e.refused(lead, "plan_units", `{"action":"split","unit":"x"}`, `action "split"`)
	e.refused(lead, "plan_units", `{"action":"create","unit":"x","path":["x"]}`, "unknown field")

	// A reservation works at once. The lead may hold more than one unit.
	e.refused(lead, "plan_units", `{"action":"assign","unit":"nothing","to":"x"}`, "nothing is not a unit")
	if out := e.mcp.OK("app", lead, "plan_units", `{"action":"assign","unit":"board:io","to":"someone"}`); !strings.Contains(out, "reserved for someone") {
		t.Errorf("assign = %q", out)
	}
	if got := e.list(worker)["board:io"]; got["state"] != "reserved" || got["reservedFor"] != "someone" {
		t.Errorf("for the worker = %v", got)
	}
	e.refused(worker, "claim_unit", `{"unit":"board:io"}`, "board:io is reserved for another client")
	e.mcp.OK("app", lead, "claim_unit", `{"unit":"board:io"}`)
	e.mcp.OK("app", lead, "claim_unit", `{"unit":"board:main"}`)
	e.mcp.OK("app", lead, "release_unit", `{"unit":"board:io"}`)
	e.mcp.OK("app", lead, "plan_units", `{"action":"assign","unit":"board:io","to":"`+e.branch(worker)+`"}`)
	e.mcp.OK("app", worker, "claim_unit", `{"unit":"board:io"}`)
	if out := e.mcp.OK("app", lead, "plan_units", `{"action":"assign","unit":"board:io","to":""}`); out != "board:io is not reserved now." {
		t.Errorf("unassign = %q", out)
	}

	// Only the lead's branch may push the plan.
	pr := gateway.Project{Name: "app", Kind: "eda", BaseBranch: "main"}
	for branch, denied := range map[string]bool{e.branch(lead): false, e.branch(worker): true} {
		var pol gate.Policy
		if err := e.cap.Policy(pr, branch, &pol); err != nil || slices.Contains(pol.DeniedPaths, units.PlanFile) != denied {
			t.Errorf("%s: denied = %v, %v", branch, pol.DeniedPaths, err)
		}
	}
	var view struct {
		Lead bool `json:"lead"`
	}
	if err := json.Unmarshal([]byte(e.mcp.OK("app", lead, "list_units", `{}`)), &view); err != nil || !view.Lead {
		t.Errorf("list_units lead = %v, %v", view.Lead, err)
	}
	e.mcp.End("app", lead)
	if l, err := e.cap.m.LeadOf("app"); err != nil || l != nil {
		t.Errorf("after the end, the lead = %+v, %v", l, err)
	}
}

func TestPlanOnTheBaseBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	repo := e.srv.Projects()[0].Repo
	push := func(content string) {
		dir := t.TempDir()
		gittest.Run(t, dir, "clone", "--quiet", repo, "c")
		c := filepath.Join(dir, "c")
		if err := os.MkdirAll(filepath.Join(c, ".sessions"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c, units.PlanFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, c, "add", "-A")
		gittest.Run(t, c, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "-m", "plan")
		gittest.Run(t, c, "push", "--quiet", "origin", "HEAD:main")
	}
	push(`{"units":[{"id":"sheet:power","paths":["boards/main/power.kicad_sch"]},{"id":"board:io","paths":["boards/io/"],"requires":["iface:a"]}]}`)
	sid := e.open()
	got := e.list(sid)
	if _, ok := got["sheet:power"]; !ok || len(got["board:io"]["requires"].([]any)) != 1 {
		t.Errorf("units with the plan = %v", got)
	}
	// A region and a function set inside it: the smaller range owns an address.
	push(`{"units":[{"id":"region:a","ranges":["0x1000-0x2000"]},{"id":"funcs:a","ranges":["0x1100-0x1200"]}]}`)
	a, b := sid, e.open()
	e.mcp.Call("app", a, "nothing", `{"address":"0x1150"}`)
	e.refused(b, "nothing", `{"address":4400}`, "funcs:a is held by branch")
	e.refused(b, "nothing", `{"address":"main"}`, "is not an address")
	e.mcp.Call("app", b, "nothing", `{"address":["0x1000","0x1fff"]}`)
	e.mcp.Call("app", b, "nothing", `{"address":"0x3000"}`)
	if got := e.list(b); got["funcs:a"]["state"] != "held" || got["region:a"]["state"] != "yours" || got["region:a"]["ranges"] == nil {
		t.Errorf("units with ranges = %v", got)
	}
	push(`{"units":[{"id":"bad id","paths":["x"]}]}`)
	other := e.open()
	var view struct {
		Units     []map[string]any `json:"units"`
		PlanError string           `json:"planError"`
	}
	if err := json.Unmarshal([]byte(e.mcp.OK("app", other, "list_units", `{}`)), &view); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(view.PlanError, "is not valid") || len(view.Units) != 3 {
		t.Errorf("a bad plan = %q, %d units", view.PlanError, len(view.Units))
	}
}
