// Package runnertest has fakes of systemd-run and systemctl for tests of the runner. Call
// testcmd.Main(runnertest.Commands) first in TestMain, and Link to make a fake.
package runnertest

import (
	"path/filepath"
	"testing"

	"github.com/Altirix/switchboard/internal/testcmd"
)

// Commands are the fakes, by the name of the tool.
//
// The fake systemd-run writes its arguments to <unit>.args and its pid to <unit>.pid, then runs the command after
// "--" in its place, in the working directory and with only the --setenv variables, as the unit would.
// The fake systemctl reads <unit>.pid for "kill --signal=SIG<x> -- <unit>" and sends the signal. It appends each
// "bind" call to <unit>.binds, and reads <unit>.binds-wait: a named pipe there holds the call. It appends each "freeze"
// and "thaw" to <unit>.freezer. "show" gives the FreezerState that follows from them, or the text of
// <unit>.freezer-state. For several properties, it gives the units that run.
var Commands = testcmd.Commands{"systemd-run": fakeSystemdRun, "systemctl": fakeSystemctl}

// Link makes the fake tool, "systemd-run" or "systemctl", in dir and gives its path. The fake keeps its records in
// dir.
func Link(tb testing.TB, dir, tool string) string {
	tb.Helper()
	path := filepath.Join(dir, tool)
	testcmd.Link(tb, path)
	return path
}
