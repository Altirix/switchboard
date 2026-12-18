package build

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// maxOutput is how much of a local build's output an error keeps.
const maxOutput = 4 << 10

// tail keeps the last bytes written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > maxOutput {
		t.b = t.b[len(t.b)-maxOutput:]
	}
	return len(p), nil
}

// local runs a build as a child of the gateway, in its own process group. Without the runner, the builder runs as
// the gateway's user, like the servers (docs/nixos.md, section 2).
func local(ctx context.Context, work string, cmd, env []string) error {
	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...) //nolint:gosec // G204: the command comes from the gateway's config.
	// Env is never nil: a nil Env gives the builder the gateway's environment.
	c.Dir, c.Env = work, append([]string{}, env...)
	out := &tail{}
	c.Stdout, c.Stderr = out, out
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 5 * time.Second
	err := c.Run()
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("the build took longer than its timeout: %w", ctx.Err())
	case err != nil:
		return fmt.Errorf("the builder failed: %w: %s", err, strings.TrimSpace(string(bytes.ToValidUTF8(out.b, nil))))
	}
	return nil
}
