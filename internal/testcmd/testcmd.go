// Package testcmd makes a test binary the command that a test runs, so a test needs no tool of the host
// (docs/testing.md, rule 5.6). A build sandbox does not have the tools where a CI runner has them.
//
// A package names its commands in a Commands map and calls Main first in TestMain. Command gives the arguments that
// run one of them. Link makes a file that runs one of them by its name, for a program that takes a path only, such
// as a git hook.
//
// The arguments, or the name of the link, select the command, not the environment. So a command runs where the
// program under test clears the environment, as systemd-run does.
package testcmd

import (
	"os"
	"testing"
)

// Flag is the first argument of a test binary that runs as a command. The command's name and arguments follow it.
const Flag = "-switchboard.testcmd"

// Func is a command. It gets the arguments after the command's name and gives the exit code.
type Func func(args []string) int

// Commands names the commands of a test binary.
type Commands map[string]Func

// Tools are commands that tests of many packages need, in place of the host's tools:
//
//	exit CODE [TEXT]         writes TEXT and a newline to stdout, and exits with CODE
//	write FILE TEXT [CODE]   writes TEXT to FILE, with $VAR in FILE expanded, and exits with CODE, 0 by default
//	wait                     writes "ready" and a newline to stdout, waits for SIGTERM, then exits with 0
var Tools = Commands{"exit": toolExit, "write": toolWrite, "wait": toolWait}

// Command gives the arguments that run the command name of this test binary with args.
func Command(tb testing.TB, name string, args ...string) []string {
	tb.Helper()
	return append([]string{self(tb), Flag, name}, args...)
}

// Link makes path a link to this test binary. Run, it runs the command with the name of the file at path, with the
// arguments that it gets.
func Link(tb testing.TB, path string) {
	tb.Helper()
	if err := os.Symlink(self(tb), path); err != nil {
		tb.Fatal(err)
	}
}

func self(tb testing.TB) string {
	tb.Helper()
	path, err := os.Executable()
	if err != nil {
		tb.Fatal(err)
	}
	return path
}
