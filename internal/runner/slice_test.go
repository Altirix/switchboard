package runner

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sliceOf gives the slice that the arguments of systemd-run name, or "" when they name none.
func sliceOf(args []string) string {
	for _, a := range args {
		if s, ok := strings.CutPrefix(a, "--slice="); ok {
			return s
		}
	}
	return ""
}

func TestUsageReadsTheCgroupsOfTheRunnersSlice(t *testing.T) {
	t.Parallel()
	for _, spec := range []UnitSpec{{Unit: "switchboard-x.service"}, {Unit: "switchboard-build-b.service", Build: true}} {
		spec.Command = []string{"/bin/true"}
		args := UnitArgs(spec)
		if want := filepath.Join("/sys/fs/cgroup", sliceOf(args)); CgroupRoot != want || sliceOf(args) == "" {
			t.Errorf("usage reads %s, but the units run in %s", CgroupRoot, want)
		}
		if slices.Contains(args, "--slice=system.slice") {
			t.Errorf("a unit runs in system.slice: %v", args)
		}
	}
}
