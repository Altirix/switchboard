package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Altirix/switchboard/internal/guard"
)

// This file is the first process of a unit's PID namespace (PrivatePIDs, see hardening). The kernel gives PID 1 of a
// namespace only the signals that it has a handler for, so a server without a SIGTERM handler would ignore the stop of
// its unit. Init runs the unit's command as its child, passes each stop signal on, and reaps the orphans of the
// namespace, as an init does.

// InitCommand is the first argument of the switchboard binary that runs Init.
const InitCommand = "init"

// initSignals are the signals that Init passes on to the command.
var initSignals = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2}

// Init runs args, "--" and then the command, as the child of this process, and gives its exit code: the command's
// own, or 128 and the number of the signal that ended it. The command gets this process's environment and standard
// streams. Init reaps every child of the namespace until the command ends.
func Init(args []string, stderr io.Writer) int {
	return initWith(args, stderr, waitAny)
}

// waitAny waits for any child of this process, as an init does.
func waitAny(_ int, ws *syscall.WaitStatus) (int, error) { return syscall.Wait4(-1, ws, 0, nil) }

// initWith is Init, with wait for the children of the command's pid. A test waits for the command only.
func initWith(args []string, stderr io.Writer, wait func(pid int, ws *syscall.WaitStatus) (int, error)) int {
	if len(args) < 2 || args[0] != "--" {
		_, _ = fmt.Fprintln(stderr, "usage: switchboard init -- <command> [args...]")
		return 2
	}
	// The command is the unit's own, from the runner's config. It outlives no call: Init waits for it.
	cmd := guard.Detached(os.Environ(), args[1], args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintln(stderr, "switchboard init:", err)
		return 127
	}
	// A signal before this line is lost, as it would be for PID 1 without a handler. SIGKILL follows the grace.
	sigs := make(chan os.Signal, len(initSignals))
	signal.Notify(sigs, initSignals...)
	defer func() {
		signal.Stop(sigs)
		close(sigs)
	}()
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
		}
	}()
	pid := cmd.Process.Pid
	return reap(pid, func(ws *syscall.WaitStatus) (int, error) { return wait(pid, ws) })
}

// reap waits for every child of this process with wait until the child pid ends, and gives that child's exit code.
func reap(pid int, wait func(*syscall.WaitStatus) (int, error)) int {
	for {
		var ws syscall.WaitStatus
		got, err := wait(&ws)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case err != nil:
			return 1
		case got != pid:
			continue
		case ws.Signaled():
			return 128 + int(ws.Signal())
		default:
			return ws.ExitStatus()
		}
	}
}
