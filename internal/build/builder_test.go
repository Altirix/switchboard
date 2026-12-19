package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testcmd"
)

var built = time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)

// newBuilder is a builder of the project app without a runner, with a fixed clock. It gives the folder of an output.
func newBuilder(t *testing.T) (*Builder, string) {
	t.Helper()
	state := t.TempDir()
	b := NewBuilder(&gateway.Config{StateDir: state}, 1, nil)
	b.Now = func() time.Time { return built }
	t.Cleanup(b.Wait)
	return b, filepath.Join(state, "projects", "app", "out", "a")
}

// writeJob writes "x" to {out}/{name}, with {name} from Vars.
func writeJob(t *testing.T) Job {
	t.Helper()
	return Job{
		Project: gateway.Project{Name: "app"}, Timeout: time.Minute, MaxBytes: 100,
		Command: testcmd.Command(t, "write", "{out}/{name}", "x"),
		Vars:    map[string]string{runner.VarName: "a.bin"},
		Manifest: func(files map[string]string, bytes int64, built time.Time) any {
			return map[string]any{"files": files, "bytes": bytes, "built": built}
		},
	}
}

func TestABuildMakesAReadyOutputWithItsManifest(t *testing.T) {
	t.Parallel()
	b, dir := newBuilder(t)

	b.Start(dir, writeJob(t))
	b.Wait()

	st := b.State(dir)
	if st.State != StateReady || len(st.Files) != 1 || st.Files["a.bin"] == "" || st.Bytes != 1 || !st.Built.Equal(built) {
		t.Errorf("state = %+v", st)
	}
}

func TestAFailedBuildStaysFailedUntilANewStart(t *testing.T) {
	t.Parallel()
	b, dir := newBuilder(t)
	bad := writeJob(t)
	bad.Command = testcmd.Command(t, "exit", "1", "broken")

	b.Start(dir, bad)
	b.Wait()
	failed := b.State(dir)
	b.Start(dir, writeJob(t))
	b.Wait()

	if failed.State != StateFailed || failed.Error == "" || !failed.Started.Equal(built) {
		t.Errorf("failed state = %+v", failed)
	}
	if st := b.State(dir); st.State != StateReady {
		t.Errorf("state after a new start = %+v", st)
	}
}

func TestAStartOfAReadyOutputBuildsNothing(t *testing.T) {
	t.Parallel()
	b, dir := newBuilder(t)
	b.Start(dir, writeJob(t))
	b.Wait()
	bad := writeJob(t)
	bad.Command = testcmd.Command(t, "exit", "1")

	st := b.Start(dir, bad)
	b.Wait()

	if st.State != StateReady || b.State(dir).State != StateReady {
		t.Errorf("start = %+v, then %+v", st, b.State(dir))
	}
}

func TestABuildingOutputIsBuiltOnceAndCannotBePurged(t *testing.T) {
	t.Parallel()
	b, dir := newBuilder(t)
	release := make(chan struct{})
	var prepared atomic.Int32
	j := writeJob(t)
	j.Prepare = func(context.Context, string) error {
		prepared.Add(1)
		<-release
		return nil
	}

	first := b.Start(dir, j)
	second := b.Start(dir, j)
	purge := b.Purge(dir)
	close(release)
	b.Wait()

	if first.State != StateBuilding || second.State != StateBuilding || !errors.Is(purge, ErrBuilding) {
		t.Errorf("first %+v, second %+v, purge %v", first, second, purge)
	}
	if n := prepared.Load(); n != 1 || b.State(dir).State != StateReady {
		t.Errorf("%d builds, state %+v", n, b.State(dir))
	}
}

func TestPurgeRemovesAnOutputSoTheNextStartBuildsIt(t *testing.T) {
	t.Parallel()
	b, dir := newBuilder(t)
	b.Start(dir, writeJob(t))
	b.Wait()

	if err := b.Purge(dir); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) || b.State(dir).State != StateNone {
		t.Errorf("after the purge: %v, %+v", err, b.State(dir))
	}
}

func TestABuildFailsWhenItsPrepareOrItsOutputFails(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		edit func(*Job)
		want string
	}{
		"prepare fails": {func(j *Job) {
			j.Prepare = func(context.Context, string) error { return errors.New("no tree") }
		}, "no tree"},
		"output too large": {func(j *Job) { j.MaxBytes = 0 }, "bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b, dir := newBuilder(t)
			j := writeJob(t)
			c.edit(&j)

			b.Start(dir, j)
			b.Wait()

			if st := b.State(dir); st.State != StateFailed || !strings.Contains(st.Error, c.want) {
				t.Errorf("state = %+v, want an error with %q", st, c.want)
			}
		})
	}
}
