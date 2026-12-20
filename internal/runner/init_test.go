package runner

import (
	"errors"
	"io"
	"os/exec"
	"slices"
	"syscall"
	"testing"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/testcmd"
)

// initCmd runs the init command of this test binary with the command args after "--".
func initCmd(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	argv := testcmd.Command(t, InitCommand, append([]string{"--"}, args...)...)
	return guard.Command(t.Context(), nil, argv[0], argv[1:]...)
}

func exitOf(t *testing.T, err error) int {
	t.Helper()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0
}

func TestInitGivesTheCommandsExitCode(t *testing.T) {
	t.Parallel()
	cmd := initCmd(t, testcmd.Command(t, "exit", "3")...)

	got := exitOf(t, cmd.Run())

	if got != 3 {
		t.Errorf("exit = %d, want 3", got)
	}
}

// A unit's stop sends SIGTERM to its first process. Init must pass it on, or a command that has a handler never
// sees it.
func TestInitPassesSIGTERMOnToTheCommand(t *testing.T) {
	t.Parallel()
	cmd := initCmd(t, testcmd.Command(t, "wait")...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(out, line); err != nil || string(line) != "ready\n" {
		t.Fatalf("first line = %q, %v", line, err)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	if got := exitOf(t, cmd.Wait()); got != 0 {
		t.Errorf("exit = %d, want 0 from the command's own handler", got)
	}
}

func TestInitRefusesACallWithoutACommand(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"--"}, {"x", "y"}} {
		argv := testcmd.Command(t, InitCommand, args...)
		got := exitOf(t, guard.Command(t.Context(), nil, argv[0], argv[1:]...).Run())
		if got != 2 {
			t.Errorf("init %v: exit = %d, want 2", args, got)
		}
	}
}

func TestAUnitWithAnInitRunsItsCommandUnderIt(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{Unit: "u", Init: "/bin/switchboard", Command: []string{"/bin/x", "-a"}})

	argv, _ := command(args)

	if !slices.Equal(argv, []string{"/bin/switchboard", InitCommand, "--", "/bin/x", "-a"}) {
		t.Errorf("command = %v", argv)
	}
}
