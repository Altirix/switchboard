package guard_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Commands{"env": printEnv})
	os.Exit(m.Run())
}

// printEnv writes each variable of its environment on a line of its own.
func printEnv([]string) int {
	for _, kv := range os.Environ() {
		_, _ = fmt.Println(kv)
	}
	return 0
}

func TestReadAllGivesAnInputWithinTheLimit(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"", "abc", "abcd"} {
		t.Run(fmt.Sprintf("%d bytes", len(in)), func(t *testing.T) {
			t.Parallel()

			b, err := guard.ReadAll(strings.NewReader(in), 4)

			if err != nil || string(b) != in {
				t.Errorf("ReadAll = %q, %v, want %q, nil", b, err, in)
			}
		})
	}
}

func TestReadAllCutsALongerInputAndSaysSo(t *testing.T) {
	t.Parallel()

	b, err := guard.ReadAll(strings.NewReader("abcde"), 4)

	if string(b) != "abcd" || !errors.Is(err, guard.ErrTooLarge) || !strings.Contains(err.Error(), "4 bytes") {
		t.Errorf("ReadAll = %q, %v, want %q and ErrTooLarge that names 4 bytes", b, err, "abcd")
	}
}

func TestReadAllPassesOnAReadError(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken")

	b, err := guard.ReadAll(io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(broken)), 4)

	if string(b) != "ab" || !errors.Is(err, broken) || errors.Is(err, guard.ErrTooLarge) {
		t.Errorf("ReadAll = %q, %v, want %q, broken", b, err, "ab")
	}
}

func TestReadAllTakesTheLargestLimit(t *testing.T) {
	t.Parallel()

	b, err := guard.ReadAll(strings.NewReader("abc"), math.MaxInt64)

	if err != nil || string(b) != "abc" {
		t.Errorf("ReadAll = %q, %v, want %q, nil", b, err, "abc")
	}
}

func TestCommandGivesANilEnvironmentNothing(t *testing.T) {
	t.Setenv("GUARD_PARENT", "secret")
	cmd := testcmd.Command(t, "env")

	out, err := guard.Command(t.Context(), nil, cmd[0], cmd[1:]...).Output()

	if err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Errorf("the child's environment = %q, %v, want it empty", out, err)
	}
}

func TestDetachedGivesANilEnvironmentNothing(t *testing.T) {
	t.Setenv("GUARD_PARENT", "secret")
	cmd := testcmd.Command(t, "env")

	out, err := guard.Detached(nil, cmd[0], cmd[1:]...).Output()

	if err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Errorf("the child's environment = %q, %v, want it empty", out, err)
	}
}

func TestDetachedGivesTheChildACopyOfEnv(t *testing.T) {
	t.Parallel()
	env := []string{"GUARD_A=1"}
	cmd := testcmd.Command(t, "env")
	c := guard.Detached(env, cmd[0], cmd[1:]...)
	env[0] = "GUARD_A=2"

	out, err := c.Output()

	if err != nil || strings.TrimSpace(string(out)) != "GUARD_A=1" {
		t.Errorf("the child's environment = %q, %v, want GUARD_A=1", out, err)
	}
}

func TestCommandGivesTheChildACopyOfEnv(t *testing.T) {
	t.Parallel()
	env := []string{"GUARD_A=1"}
	cmd := testcmd.Command(t, "env")
	c := guard.Command(t.Context(), env, cmd[0], cmd[1:]...)
	env[0] = "GUARD_A=2"

	out, err := c.Output()

	if err != nil || strings.TrimSpace(string(out)) != "GUARD_A=1" {
		t.Errorf("the child's environment = %q, %v, want GUARD_A=1", out, err)
	}
}

func TestCommandEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := testcmd.Command(t, "env")

	err := guard.Command(ctx, nil, cmd[0], cmd[1:]...).Run()

	if !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
}
