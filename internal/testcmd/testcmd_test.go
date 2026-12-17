package testcmd_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Altirix/switchboard/internal/testcmd"
)

// say writes its arguments to stdout and exits with the code of the first one.
func say(args []string) int {
	_, _ = fmt.Fprint(os.Stdout, strings.Join(args[1:], " "))
	code, _ := strconv.Atoi(args[0])
	return code
}

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, testcmd.Commands{"say": say})
	os.Exit(m.Run())
}

func run(t *testing.T, argv ...string) (string, string, int) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...) //nolint:gosec // G204: the test binary.
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

func TestACommandRunsWithItsArgumentsAndGivesItsCode(t *testing.T) {
	t.Parallel()

	out, _, code := run(t, testcmd.Command(t, "say", "3", "hello", "there")...)

	if out != "hello there" || code != 3 {
		t.Errorf("out %q, code %d", out, code)
	}
}

func TestALinkRunsTheCommandOfItsName(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "say")
	testcmd.Link(t, path)

	out, _, code := run(t, path, "0", "linked")

	if out != "linked" || code != 0 {
		t.Errorf("out %q, code %d", out, code)
	}
}

func TestAnUnknownCommandFails(t *testing.T) {
	t.Parallel()

	_, errOut, code := run(t, testcmd.Command(t, "shout")...)

	if code != 127 || !strings.Contains(errOut, "no command shout") {
		t.Errorf("code %d, stderr %q", code, errOut)
	}
}

func TestTheFlagWithoutANameFails(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	_, _, code := run(t, self, testcmd.Flag)

	if code != 127 {
		t.Errorf("code %d", code)
	}
}

func TestExitWritesItsTextAndGivesItsCode(t *testing.T) {
	t.Parallel()

	out, _, code := run(t, testcmd.Command(t, "exit", "4", "broken")...)

	if out != "broken\n" || code != 4 {
		t.Errorf("out %q, code %d", out, code)
	}
}

func TestWriteExpandsTheVariablesOfItsFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	argv := testcmd.Command(t, "write", "$DIR/a", "made", "3")
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...) //nolint:gosec // G204: the test binary.
	cmd.Env = []string{"DIR=" + dir}

	err := cmd.Run()

	b, readErr := os.ReadFile(filepath.Join(dir, "a")) //nolint:gosec // G304: the test's own folder.
	if cmd.ProcessState.ExitCode() != 3 || readErr != nil || string(b) != "made" {
		t.Errorf("code %d (%v), file %q (%v)", cmd.ProcessState.ExitCode(), err, b, readErr)
	}
}

func TestWriteWithoutItsTextFails(t *testing.T) {
	t.Parallel()

	_, errOut, code := run(t, testcmd.Command(t, "write", filepath.Join(t.TempDir(), "a"))...)

	if code != 2 || !strings.Contains(errOut, "want FILE TEXT") {
		t.Errorf("code %d, stderr %q", code, errOut)
	}
}

func TestWaitRunsUntilSIGTERM(t *testing.T) {
	t.Parallel()
	argv := testcmd.Command(t, "wait")
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...) //nolint:gosec // G204: the test binary.
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Fatalf("first line %q, %v", line, err)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()

	if err != nil || cmd.ProcessState.ExitCode() != 0 {
		t.Errorf("wait ended with %v", err)
	}
}

// recorder is a testing.TB that keeps the message of Fatal, so a test can see a helper fail.
type recorder struct {
	testing.TB

	fatal string
}

func (*recorder) Helper()             {}
func (r *recorder) Fatal(args ...any) { r.fatal = fmt.Sprint(args...) }

func TestALinkOverAFileFails(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "say")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &recorder{TB: t}

	testcmd.Link(r, path)

	if !strings.Contains(r.fatal, "file exists") {
		t.Errorf("fatal = %q", r.fatal)
	}
}
