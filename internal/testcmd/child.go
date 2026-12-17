package testcmd

// This file holds only code that runs in the child process, which reports no coverage to the test that started it.
// ci/coverage.json lists it in childOnlyFiles, so the changed-line check leaves it out.

import (
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
)

// Main runs a command and exits, when this test binary runs as one: with Flag as its first argument, or by a Link
// with the name of a command. Else it returns. Call it first in TestMain, before testmcp.MainIfChild, which stops a
// test binary that the test binary started.
func Main(sets ...Commands) {
	all := Commands{}
	for _, s := range sets {
		maps.Copy(all, s)
	}
	var name string
	var args []string
	switch {
	case len(os.Args) >= 3 && os.Args[1] == Flag:
		name, args = os.Args[2], os.Args[3:]
	case all[filepath.Base(os.Args[0])] != nil:
		name, args = filepath.Base(os.Args[0]), os.Args[1:]
	case len(os.Args) >= 2 && os.Args[1] == Flag:
		name = "(none)"
	default:
		return
	}
	f, ok := all[name]
	if !ok {
		_, _ = fmt.Fprintf(os.Stderr, "testcmd: this test binary has no command %s\n", name)
		exit(127)
	}
	exit(f(args))
}

// exit ends the command without the race detector's end of run, which sleeps a second (docs/testing.md, rule 7.3).
func exit(code int) { syscall.Exit(code) }

func toolExit(args []string) int {
	if len(args) > 1 {
		_, _ = fmt.Fprintln(os.Stdout, args[1])
	}
	return code(args, 0)
}

func toolWrite(args []string) int {
	if len(args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "write: want FILE TEXT [CODE]")
		return 2
	}
	if err := os.WriteFile(os.ExpandEnv(args[0]), []byte(args[1]), 0o600); err != nil { //nolint:gosec // G703: a test's own file.
		_, _ = fmt.Fprintln(os.Stderr, "write:", err)
		return 1
	}
	return code(args, 2)
}

func toolWait([]string) int {
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	_, _ = fmt.Fprintln(os.Stdout, "ready")
	<-term
	return 0
}

// code is the exit code at args[i], 0 when there is none.
func code(args []string, i int) int {
	if i >= len(args) {
		return 0
	}
	n, err := strconv.Atoi(args[i])
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "testcmd: bad exit code", args[i])
		return 2
	}
	return n
}
