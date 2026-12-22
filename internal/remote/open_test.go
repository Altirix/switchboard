package remote

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const cannotOpen = "cannot open all files of the session"

// unitsFiles gives each file but the folder top to another user than the owner of top, as the units' files are.
func unitsFiles(fi fs.FileInfo) uint32 {
	if fi.Name() == "." || fi.Name() == "gateway" {
		return 1
	}
	return 2
}

func modeOf(t *testing.T, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	must(t, err)
	return fi.Mode()
}

func TestOpenTreeOpensWhatTheUnitsClosedToTheirGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	must(t, os.WriteFile(outside, nil, 0o600))
	closed := filepath.Join(dir, "closed")
	must(t, os.Mkdir(closed, 0o700))
	must(t, os.WriteFile(filepath.Join(closed, "file"), nil, 0o600))
	must(t, os.WriteFile(filepath.Join(closed, "gateway"), nil, 0o600))
	must(t, os.Symlink(outside, filepath.Join(closed, "link")))

	must(t, openTree(dir, unitsFiles))

	for path, want := range map[string]fs.FileMode{
		closed:                           fs.ModeDir | 0o770,
		filepath.Join(closed, "file"):    0o660,
		filepath.Join(closed, "gateway"): 0o600,
		outside:                          0o600,
	} {
		if got := modeOf(t, path); got != want {
			t.Errorf("%s has mode %v, want %v", path, got, want)
		}
	}
}

func TestOpenModeKeepsTheOtherBits(t *testing.T) {
	t.Parallel()
	for mode, want := range map[fs.FileMode]fs.FileMode{0o700: 0o760, 0o604: 0o664, fs.ModeDir | 0o705: 0o775, fs.ModeDir | fs.ModeSticky | 0o770: 0o770} {
		if got, ok := openMode(mode); !ok || got != want {
			t.Errorf("openMode(%v) = %v, %v, want %v", mode, got, ok, want)
		}
	}
	for _, mode := range []fs.FileMode{0o660, 0o775, fs.ModeDir | 0o770, fs.ModeNamedPipe | 0o600, fs.ModeSymlink | 0o700} {
		if got, ok := openMode(mode); ok {
			t.Errorf("openMode(%v) = %v, want no change", mode, got)
		}
	}
}

// The runner may have started again since the session began, so it does not know the session.
func TestAnEndOpensTheFolderOfASessionThatTheRunnerDoesNotKnow(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	dir := sessionDir(t, r)
	must(t, os.Symlink("/", filepath.Join(filepath.Dir(dir), "S2")))

	must(t, r.client.End(ctx(t), EndRequest{Session: "S1", Remove: true, Open: "app"}))
	must(t, r.client.End(ctx(t), EndRequest{Session: "S3", Remove: true, Open: "app"}))
	if got := r.logs.String(); strings.Contains(got, cannotOpen) {
		t.Errorf("an end of a session whose folder is sound, or gone, warned: %s", got)
	}
	must(t, r.client.End(ctx(t), EndRequest{Session: "S2", Remove: true, Open: "app"}))

	if !strings.Contains(r.logs.String(), cannotOpen) {
		t.Error("the runner opened a folder through a link")
	}
}

func TestARunnerStopsTheUnitsOfItsLastRunOnly(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	_, err := r.start(sessionReq("web"))
	must(t, err)
	unit := "switchboard-s1.service"
	waitFor(t, "the unit to run", func() bool { got, _ := r.agent.leftovers(); return len(got) == 1 })
	must(t, os.WriteFile(filepath.Join(r.fake, "switchboard.slice.freezer"), []byte("freeze\n"), 0o600))
	next, other := &Agent{cfg: r.cfg, log: r.agent.log}, &Agent{cfg: r.cfg, log: r.agent.log}
	other.cfg.Name, other.cfg.Shared = "web", false

	must(t, other.stopLeftovers())
	if got := freezes(r, "switchboard.slice"); !runsServer(r.agent) || got != "freeze" {
		t.Fatalf("another runner of the host stopped the unit, or thawed the slice: %q", got)
	}
	must(t, next.stopLeftovers())

	waitFor(t, "the unit to end", func() bool { return !runsServer(r.agent) })
	if _, err := os.Stat(filepath.Join(r.fake, unit+".stopped")); err != nil {
		t.Errorf("the runner did not wait for the end of the unit: %v", err)
	}
	if got := freezes(r, "switchboard.slice"); got != "freeze thaw" {
		t.Errorf("the slice of a bind that broke: %q", got)
	}
}

func TestARunnerStopsLeftoversBeforeItConnects(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	_, err := r.start(sessionReq("web"))
	must(t, err)
	waitFor(t, "the unit to run", func() bool { got, _ := r.agent.leftovers(); return len(got) == 1 })
	next, err := New(r.cfg, "test", r.agent.log)
	must(t, err)
	stopped, cancel := context.WithCancel(context.Background())
	cancel()

	must(t, next.Run(stopped))

	waitFor(t, "the unit of the first run to end", func() bool { return !runsServer(r.agent) })
}

func TestFirstErrorSkipsAFileThatIsGone(t *testing.T) {
	t.Parallel()
	one, two := errors.New("one"), errors.New("two")
	for _, c := range []struct{ first, next, want error }{
		{nil, nil, nil}, {nil, one, one}, {one, two, one}, {one, nil, one}, {nil, fs.ErrNotExist, nil}, {one, fs.ErrNotExist, one},
	} {
		if got := firstError(c.first, c.next); !errors.Is(got, c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("firstError(%v, %v) = %v, want %v", c.first, c.next, got, c.want)
		}
	}
}

func TestARunnerNotSharedOpensNoFolder(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	sessions := filepath.Join(r.cfg.StateDir, "projects", "app", "sessions")
	must(t, os.MkdirAll(sessions, 0o700))
	must(t, os.Symlink("/", filepath.Join(sessions, "S1")))

	must(t, r.client.End(ctx(t), EndRequest{Session: "S1", Remove: true, Open: "app"}))

	if got := r.logs.String(); strings.Contains(got, cannotOpen) {
		t.Errorf("the runner went to the folder of a session of the gateway: %s", got)
	}
}
