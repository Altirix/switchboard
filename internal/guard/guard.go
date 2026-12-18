// Package guard holds the one way to do two risky things: read outside input, and start a child process.
//
// ReadAll reads with a bound, so a peer cannot make the process hold an input of any size. Command and Detached give
// a child an explicit environment, so a child never gets the process's environment, with its secrets, by mistake. The
// lint rules of .golangci.yml refuse io.ReadAll, the unbounded line reads of bufio.Reader and exec.Command outside
// this package (docs/developer-guide.md, section 14).
package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
)

// ErrTooLarge is the error of ReadAll when the input is longer than its limit.
var ErrTooLarge = errors.New("the input is too large")

// ReadAll reads r to its end, but reads at most limit bytes, which must not be negative. When r holds more, it
// gives the first limit bytes and an error that wraps ErrTooLarge and names the limit.
func ReadAll(r io.Reader, limit int64) ([]byte, error) {
	// One byte more than the limit tells a longer input from one of exactly limit bytes.
	n := limit
	if n < math.MaxInt64 {
		n++
	}
	b, err := io.ReadAll(io.LimitReader(r, n))
	if int64(len(b)) > limit {
		return b[:limit], fmt.Errorf("%w: it has more than %d bytes", ErrTooLarge, limit)
	}
	return b, err
}

// Command gives the command path with args, which ctx ends. The child gets env as its whole environment: a copy,
// never nil, because a nil Env gives the child the environment of this process. A caller that means to pass that
// environment on passes os.Environ().
func Command(ctx context.Context, env []string, path string, args ...string) *exec.Cmd {
	return withEnv(exec.CommandContext(ctx, path, args...), env) //nolint:gosec // G204: each caller checks its command and arguments.
}

// Detached is Command for a process that no context ends: one that outlives the request that starts it, or one
// that returns at once. Its caller ends it.
func Detached(env []string, path string, args ...string) *exec.Cmd {
	return withEnv(exec.Command(path, args...), env) //nolint:gosec,noctx // G204: each caller checks its command and arguments. No context ends the process.
}

func withEnv(cmd *exec.Cmd, env []string) *exec.Cmd {
	cmd.Env = append([]string{}, env...)
	return cmd
}
