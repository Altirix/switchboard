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
		if got := Init(args, io.Discard); got != 2 {
			t.Errorf("init %v: exit = %d, want 2", args, got)
		}
	}
}

func TestInitGives127ForACommandThatDoesNotStart(t *testing.T) {
	t.Parallel()
	if got := Init([]string{"--", "/nonexistent/switchboard-test-command"}, io.Discard); got != 127 {
		t.Errorf("exit = %d, want 127", got)
	}
}

func TestInitWithGivesTheCommandsExitCodeInThisProcess(t *testing.T) {
	t.Parallel()
	if got := initWith(append([]string{"--"}, testcmd.Command(t, "exit", "3")...), io.Discard, waitPid); got != 3 {
		t.Errorf("exit = %d, want 3", got)
	}
}

// waitPid waits for the child pid only, so that the test reaps no child of another test.
func waitPid(pid int, ws *syscall.WaitStatus) (int, error) { return syscall.Wait4(pid, ws, 0, nil) }

// waitResult is one answer of a wait.
type waitResult struct {
	pid int
	ws  syscall.WaitStatus
	err error
}

// waits gives a wait function that answers with each of results in turn.
func waits(results ...waitResult) func(*syscall.WaitStatus) (int, error) {
	i := 0
	return func(ws *syscall.WaitStatus) (int, error) {
		r := results[i]
		i++
		*ws = r.ws
		return r.pid, r.err
	}
}

func TestReapWaitsForTheCommandPastOrphansAndInterrupts(t *testing.T) {
	t.Parallel()
	const exited3, killedByTerm = syscall.WaitStatus(3 << 8), syscall.WaitStatus(syscall.SIGTERM)
	for name, tc := range map[string]struct {
		results []waitResult
		want    int
	}{
		"its exit code":           {[]waitResult{{pid: 7, ws: exited3}}, 3},
		"past an interrupt":       {[]waitResult{{err: syscall.EINTR}, {pid: 7, ws: exited3}}, 3},
		"past an orphan":          {[]waitResult{{pid: 9, ws: killedByTerm}, {pid: 7, ws: exited3}}, 3},
		"128 and its signal":      {[]waitResult{{pid: 7, ws: killedByTerm}}, 128 + int(syscall.SIGTERM)},
		"1 when no child is left": {[]waitResult{{err: syscall.ECHILD}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := reap(7, waits(tc.results...)); got != tc.want {
				t.Errorf("reap = %d, want %d", got, tc.want)
			}
		})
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
