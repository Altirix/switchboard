package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// defaultCgroupRoot is CgroupRoot before a test changes it.
var defaultCgroupRoot = CgroupRoot

// sliceOf gives the slice that the arguments of systemd-run name, or "" when they name none.
func sliceOf(args []string) string {
	for _, a := range args {
		if s, ok := strings.CutPrefix(a, "--slice="); ok {
			return s
		}
	}
	return ""
}

func TestEveryUnitOfTheRunnerRunsInOneSlice(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sidecar := e.request(testmcp.ModeSidecar)
	sidecar.Sidecar = "engine"
	build, _ := e.build(t, "B9", testcmd.Command(t, "exit", "0"))
	build.Build = true
	requests := map[string]Request{
		"server":  e.request(testmcp.ModeServe),
		"sidecar": sidecar,
		"probe":   {Kind: "code", Probe: true, Dir: filepath.Join(e.cfg.StateDir, "probe", "code"), Command: []string{os.Args[0]}},
		"build":   build,
	}
	slicesSeen := map[string]bool{}
	for name, req := range requests {
		args, err := e.srv.spawnArgs(&req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s := sliceOf(args)
		if !strings.HasSuffix(s, ".slice") {
			t.Errorf("the %s's unit names no slice: %v", name, args)
		}
		slicesSeen[s] = true
	}
	if len(slicesSeen) != 1 {
		t.Errorf("the units are in %d slices, want one: %v", len(slicesSeen), slicesSeen)
	}
}

func TestUsageReadsTheCgroupsOfTheRunnersSlice(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{Unit: "switchboard-x.service", Command: []string{"/bin/true"}})
	if want := filepath.Join("/sys/fs/cgroup", sliceOf(args)); defaultCgroupRoot != want || sliceOf(args) == "" {
		t.Errorf("usage reads %s, but the units run in %s", defaultCgroupRoot, want)
	}
	if slices.Contains(args, "--slice=system.slice") {
		t.Errorf("a unit runs in system.slice: %v", args)
	}
}
