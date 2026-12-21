package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools)
	os.Exit(m.Run())
}

// fakeRunner is a runner of builds that keeps each request and ends with code, or fails with err.
type fakeRunner struct {
	code int
	err  error
	got  []remote.BuildRequest
}

func (f *fakeRunner) run(ctx context.Context, r remote.BuildRequest) (int, error) {
	f.got = append(f.got, r)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return f.code, f.err
}

var app = gateway.Project{Name: "app", Kind: "re"}

// viewJob is the render of a commit of app.
func viewJob() *Job {
	return &Job{Project: app, Builder: runner.BuilderView, Vars: map[string]string{runner.VarCommit: strings.Repeat("c", 40)}}
}

// localJob runs command without the runner.
func localJob(command []string, env map[string]string) *Job {
	return &Job{Project: app, Command: command, Env: env}
}

func TestABuildAsksTheRunnerForItsBuilder(t *testing.T) {
	t.Parallel()
	f := &fakeRunner{}

	if err := Exec(t.Context(), f.run, viewJob(), "B1", t.TempDir()); err != nil {
		t.Fatal(err)
	}

	want := remote.BuildRequest{Kind: "re", Project: "app", ID: "B1", Builder: runner.BuilderView, Vars: viewJob().Vars}
	if len(f.got) != 1 || !reflect.DeepEqual(f.got[0], want) {
		t.Errorf("requests = %+v", f.got)
	}
}

func TestAFailedBuildNamesItsCodeAndUnit(t *testing.T) {
	t.Parallel()
	f := &fakeRunner{code: 3}

	err := Exec(t.Context(), f.run, viewJob(), "B1", t.TempDir())

	if err == nil || !strings.Contains(err.Error(), "code 3") || !strings.Contains(err.Error(), "switchboard-build-b1") {
		t.Errorf("err = %v", err)
	}
}

func TestABuildPastItsTimeoutSaysSo(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := Exec(ctx, (&fakeRunner{}).run, viewJob(), "B1", t.TempDir())

	if err == nil || !strings.Contains(err.Error(), "longer than its timeout") {
		t.Errorf("err = %v", err)
	}
}

func TestARunnerErrorFailsTheBuild(t *testing.T) {
	t.Parallel()
	f := &fakeRunner{err: errors.New("the runner's config has no view builder")}

	err := Exec(t.Context(), f.run, viewJob(), "B1", t.TempDir())

	if err == nil || !strings.Contains(err.Error(), "runner's config") {
		t.Errorf("err = %v", err)
	}
}

func TestALocalBuildGivesTheEndOfItsOutputWhenItFails(t *testing.T) {
	t.Parallel()

	err := Exec(t.Context(), nil, localJob(testcmd.Command(t, "exit", "1", "broken"), nil), "B1", t.TempDir())

	if err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("err = %v", err)
	}
}

func TestALocalBuildWithoutEnvironmentGetsNone(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	// The write tool expands $PATH in the file's name. The gateway's PATH has a slash, so a builder that got it would
	// fail to write.
	cmd := testcmd.Command(t, "write", filepath.Join(work, "path-$PATH"), "x")

	err := Exec(t.Context(), nil, localJob(cmd, nil), "B1", work)

	if _, statErr := os.Stat(filepath.Join(work, "path-")); err != nil || statErr != nil {
		t.Fatalf("err = %v, %v: want a builder without the gateway's PATH", err, statErr)
	}
}

// write makes the files of a build's output: slash path to content.
func write(t *testing.T, files map[string]string) string {
	t.Helper()
	out := t.TempDir()
	for name, body := range files {
		path := filepath.Join(out, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestFilesListsEachFileBySlashPathWithItsSum(t *testing.T) {
	t.Parallel()
	out := write(t, map[string]string{"a": "abc", "d/b": ""})

	files, total, err := Files(out, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"a":   "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
		"d/b": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}
	if len(files) != len(want) || files["a"] != want["a"] || files["d/b"] != want["d/b"] || total != 3 {
		t.Errorf("Files = %v, %d", files, total)
	}
}

func TestFilesRefusesALink(t *testing.T) {
	t.Parallel()
	out := write(t, map[string]string{"a": "abc"})
	if err := os.Symlink("/etc/passwd", filepath.Join(out, "l")); err != nil {
		t.Fatal(err)
	}

	_, _, err := Files(out, 10)

	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("err = %v", err)
	}
}

func TestFilesRefusesMoreThanItsLimit(t *testing.T) {
	t.Parallel()
	out := write(t, map[string]string{"a": "abc", "b": "def"})

	_, _, err := Files(out, 5)

	if err == nil || !strings.Contains(err.Error(), "more than 5 bytes") {
		t.Errorf("err = %v", err)
	}
}

// A file with holes takes no room on the disk, but a read of it could take days.
func TestFilesRefusesAHugeFileBeforeItReadsIt(t *testing.T) {
	t.Parallel()
	out := write(t, map[string]string{"a": "abc", "b": ""})
	if err := os.Truncate(filepath.Join(out, "b"), 1<<40); err != nil {
		t.Fatal(err)
	}

	_, _, err := Files(out, 5)

	if err == nil || !strings.Contains(err.Error(), "more than 5 bytes") {
		t.Errorf("err = %v", err)
	}
}

func TestFilesAllowsExactlyItsLimit(t *testing.T) {
	t.Parallel()
	out := write(t, map[string]string{"a": "abc", "b": "def"})

	_, total, err := Files(out, 6)

	if err != nil || total != 6 {
		t.Errorf("Files = %d, %v", total, err)
	}
}

func TestFilesOfAMissingFolderFails(t *testing.T) {
	t.Parallel()

	_, _, err := Files(filepath.Join(t.TempDir(), "none"), 10)

	if err == nil {
		t.Error("no error")
	}
}

func TestALocalBuildFillsInItsTemplates(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	j := localJob(testcmd.Command(t, "write", "$OUT/{name}", "x"), map[string]string{"OUT": "{out}"})
	j.Vars = map[string]string{runner.VarName: "a.bin"}
	if err := os.MkdirAll(filepath.Join(work, "out"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := Exec(t.Context(), nil, j, "B1", work); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(work, "out", "a.bin")); err != nil {
		t.Error(err)
	}
}

func TestReplaceKeepsTheOldOutputWhenTheNewOneIsMissing(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "entry")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := replace(dir, filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Fatal("replace from a missing folder worked")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the old output is gone: %v", err)
	}
	if err := replace(dir, ""); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(dir + "*"); len(left) != 0 {
		t.Errorf("a purge left %v", left)
	}
}
