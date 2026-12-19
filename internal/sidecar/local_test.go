package sidecar

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/testcmd"
)

// localCommands are commands of a sidecar that tells its environment, or leaves a process behind.
var localCommands = testcmd.Commands{
	// environ FILE writes the environment to FILE, one variable a line.
	"environ": func(args []string) int {
		if os.WriteFile(args[0], []byte(strings.Join(os.Environ(), "\n")), 0o600) != nil {
			return 1
		}
		return 0
	},
	// detach SOCKET starts "hold SOCKET" in a new session, with this process's output, and exits.
	"detach": func(args []string) int {
		cmd := exec.CommandContext(context.Background(), os.Args[0], testcmd.Flag, "hold", args[0]) //nolint:gosec // G204: a test's own command.
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if cmd.Start() != nil {
			return 1
		}
		return 0
	},
	// hold SOCKET connects to SOCKET and lives until the test closes the connection.
	"hold": func(args []string) int {
		var d net.Dialer
		c, err := d.DialContext(context.Background(), "unix", args[0])
		if err != nil {
			return 1
		}
		_, _ = io.Copy(io.Discard, c)
		return 0
	},
}

func TestLocalSidecarWithoutEnvironmentGetsNone(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "environ")
	args := testcmd.Command(t, "environ", out)

	p, err := Local(context.Background(), Spec{Name: "env", Path: args[0], Args: args[1:]})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()

	b, err := os.ReadFile(out) //nolint:gosec // G304: the test's own file.
	if err != nil || len(b) != 0 {
		// The count only: the variables may hold secrets of the machine that runs the test.
		t.Fatalf("the sidecar got %d variables, %v: want none of the gateway's", strings.Count(string(b), "\n")+1, err)
	}
}

func TestLocalSidecarIsDoneWhenALeftProcessHoldsItsOutput(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "s")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	args := testcmd.Command(t, "detach", sock)
	var stderr strings.Builder

	p, err := Local(context.Background(), Spec{Name: "detach", Path: args[0], Args: args[1:], Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	held, err := ln.Accept() // The left process runs, with the output.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })

	select {
	case <-p.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the sidecar is not done while a left process holds its output")
	}
}
