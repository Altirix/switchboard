package child

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/testcmd"
)

// detachCommands are the commands of a server that leaves a process behind, in a session of its own.
var detachCommands = testcmd.Commands{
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

// lockedBuffer is a standard error that the child writes while the test may read it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func TestStopReturnsWhenALeftProcessHoldsTheOutput(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "s")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	args := testcmd.Command(t, "detach", sock)
	p, err := Start(Spec{Path: args[0], Args: args[1:], Stderr: &lockedBuffer{}})
	if err != nil {
		t.Fatal(err)
	}
	held, err := ln.Accept() // The left process runs, with the output.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	stopped := make(chan struct{})

	go func() {
		p.Stop(10 * time.Millisecond)
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(wait):
		t.Fatal("Stop did not return while a left process held the output")
	}
}
