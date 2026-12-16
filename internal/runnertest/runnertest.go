// Package runnertest has fakes of systemd-run and systemctl for tests of the runner. A test binary acts as a fake
// when FakeVar is set: call RunIfFake first in TestMain.
package runnertest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// FakeVar makes the test binary act as systemd-run or systemctl. DirVar is where the fakes keep their records.
const (
	FakeVar = "RUNNER_TEST_FAKE"
	DirVar  = "RUNNER_TEST_DIR"
)

// RunIfFake acts as systemd-run or systemctl when fakeVar is set, and exits.
//
// The fake systemd-run writes its arguments to <unit>.args and its pid to <unit>.pid, then runs the command after
// "--" in its place, in the working directory and with only the --setenv variables, as the unit would.
// The fake systemctl reads <unit>.pid for "kill --signal=SIG<x> -- <unit>" and sends the signal. It appends each
// "bind" call to <unit>.binds.
func RunIfFake() {
	mode, dir := os.Getenv(FakeVar), os.Getenv(DirVar)
	switch mode {
	case "":
		return
	case "systemd-run":
		fakeSystemdRun(dir, os.Args[1:])
	case "systemctl":
		fakeSystemctl(dir, os.Args[1:])
	}
	os.Exit(2)
}

func fakeSystemdRun(dir string, args []string) {
	var unit, work string
	var env []string
	for i, a := range args {
		switch {
		case a == "--":
			record(dir, unit+".args", strings.Join(args, "\n"))
			record(dir, unit+".pid", strconv.Itoa(os.Getpid()))
			must(os.Chdir(work))
			must(syscall.Exec(args[i+1], args[i+1:], env)) //nolint:gosec // G204: a test fake.
		case strings.HasPrefix(a, "--unit="):
			unit = strings.TrimPrefix(a, "--unit=")
		case strings.HasPrefix(a, "--working-directory="):
			work = strings.TrimPrefix(a, "--working-directory=")
		case strings.HasPrefix(a, "--setenv="):
			env = append(env, strings.TrimPrefix(a, "--setenv="))
		}
	}
}

// record writes a file of the fake in the test's folder.
func record(dir, name, data string) {
	must(os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600)) //nolint:gosec // G703: a test fake.
}

func fakeSystemctl(dir string, args []string) {
	if len(args) >= 4 && args[0] == "bind" {
		// bind [--read-only] -- <unit> <path> <path>: the fake appends the call to <unit>.binds.
		unit := args[len(args)-3]
		f, err := os.OpenFile(filepath.Join(dir, unit+".binds"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: a test fake.
		must(err)
		_, err = fmt.Fprintln(f, strings.Join(args, " "))
		must(errors.Join(err, f.Close()))
		os.Exit(0)
	}
	if len(args) != 4 || args[0] != "kill" || args[2] != "--" {
		fmt.Fprintln(os.Stderr, "fake systemctl: bad arguments", args)
		os.Exit(1)
	}
	b, err := os.ReadFile(filepath.Join(dir, args[3]+".pid")) //nolint:gosec // G304: a test fake.
	must(err)
	pid, err := strconv.Atoi(string(b))
	must(err)
	sig := map[string]syscall.Signal{"--signal=SIGTERM": syscall.SIGTERM, "--signal=SIGKILL": syscall.SIGKILL}[args[1]]
	must(syscall.Kill(pid, sig))
	os.Exit(0)
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake:", err)
		os.Exit(1)
	}
}

// Script writes a shell script to dir that runs this test binary as the fake mode, "systemd-run" or "systemctl",
// with its records in fakeDir. It gives the script's path.
func Script(dir, mode, fakeDir string) (string, error) {
	path := filepath.Join(dir, mode)
	body := "#!/bin/sh\nexec env " + FakeVar + "=" + mode + " " + DirVar + "=" + fakeDir + " " + os.Args[0] + ` "$@"` + "\n"
	return path, os.WriteFile(path, []byte(body), 0o700) //nolint:gosec // G306: the fake must run.
}
