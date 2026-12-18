package runnertest

// This file holds only code that runs in the child process, which reports no coverage to the test that started it.
// ci/coverage.json lists it in childOnlyFiles, so the changed-line check leaves it out.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// records is the folder of the fake's records: the folder of the link that runs it.
func records() string { return filepath.Dir(os.Args[0]) }

func fakeSystemdRun(args []string) int {
	var unit, work string
	var env []string
	for i, a := range args {
		switch {
		case a == "--":
			if err := errors.Join(record(unit+".args", strings.Join(args, "\n")), record(unit+".pid", strconv.Itoa(os.Getpid())),
				os.Chdir(work)); err != nil {
				return fail(err)
			}
			return fail(syscall.Exec(args[i+1], args[i+1:], env)) //nolint:gosec // G204: a test fake.
		case strings.HasPrefix(a, "--unit="):
			unit = strings.TrimPrefix(a, "--unit=")
		case strings.HasPrefix(a, "--working-directory="):
			work = strings.TrimPrefix(a, "--working-directory=")
		case strings.HasPrefix(a, "--setenv="):
			env = append(env, strings.TrimPrefix(a, "--setenv="))
		}
	}
	return fail(errors.New("no command after --"))
}

// record writes a file of the fake in its records folder.
func record(name, data string) error {
	return os.WriteFile(filepath.Join(records(), name), []byte(data), 0o600)
}

func fakeSystemctl(args []string) int {
	if len(args) >= 4 && args[0] == "bind" {
		// bind [--read-only] -- <unit> <path> <path>: the fake appends the call to <unit>.binds.
		unit := args[len(args)-3]
		f, err := os.OpenFile(filepath.Join(records(), unit+".binds"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: a test fake.
		if err != nil {
			return fail(err)
		}
		_, err = fmt.Fprintln(f, strings.Join(args, " "))
		if err := errors.Join(err, f.Close()); err != nil {
			return fail(err)
		}
		return 0
	}
	if len(args) == 4 && args[0] == "stop" {
		args = []string{"kill", "--signal=SIGTERM", "--", args[3]} // As systemd does first.
	}
	if len(args) != 4 || args[0] != "kill" || args[2] != "--" {
		return fail(fmt.Errorf("bad arguments %v", args))
	}
	b, err := os.ReadFile(filepath.Join(records(), args[3]+".pid"))
	if err != nil {
		return fail(err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		return fail(err)
	}
	sig := map[string]syscall.Signal{"--signal=SIGTERM": syscall.SIGTERM, "--signal=SIGKILL": syscall.SIGKILL}[args[1]]
	return fail(syscall.Kill(pid, sig))
}

// fail reports err and gives the exit code: 0 when err is nil.
func fail(err error) int {
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintln(os.Stderr, "fake:", err)
	return 1
}
