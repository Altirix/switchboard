package runner

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, runnertest.Commands, testcmd.Commands{InitCommand: func(args []string) int { return Init(args, os.Stderr) }})
	os.Exit(m.Run())
}

var quiet = slog.New(slog.DiscardHandler)

// command gives the command and the environment of systemd-run's arguments.
func command(args []string) (argv, env []string) {
	i := slices.Index(args, "--")
	for _, a := range args[:i] {
		if v, ok := strings.CutPrefix(a, "--setenv="); ok {
			env = append(env, v)
		}
	}
	return args[i+1:], env
}

func TestExpandFillsInTheTemplatesButNotThePath(t *testing.T) {
	t.Parallel()
	values := Values{"{workspace}": "/w", "{sidecar.a.socket}": "/s/a.sock"}

	argv, env := Expand([]string{"/bin/{workspace}", "--dir={workspace}", "{sidecar.a.socket}", "{other}"},
		map[string]string{"SOCK": "{sidecar.a.socket}", "BASE": "mine"}, values, map[string]string{"BASE": "base", "B": "1"})

	if !slices.Equal(argv, []string{"/bin/{workspace}", "--dir=/w", "/s/a.sock", "{other}"}) {
		t.Errorf("argv = %q", argv)
	}
	if !slices.Equal(env, []string{"B=1", "BASE=mine", "SOCK=/s/a.sock"}) {
		t.Errorf("env = %q", env)
	}
}

func TestUnitArgsSortTheEnvironmentAndSetLimits(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{
		Unit: "u", User: "x", Group: "g", StateDir: "/s", SessionDir: "/s/a", Workdir: "/s/a",
		Env: []string{"B=2", "A=1"}, Command: []string{"/bin/x", "y"}, Limits: Limits{MemoryMax: 1 << 20},
	})
	argv, env := command(args)
	if !slices.Equal(env, []string{"A=1", "B=2"}) || !slices.Equal(argv, []string{"/bin/x", "y"}) {
		t.Errorf("env %q, argv %q", env, argv)
	}
	if !slices.Contains(args, "--property=MemoryMax=1048576") || slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "TasksMax") }) {
		t.Errorf("limits: %v", args)
	}
}

func TestAUnitWithoutASharedTmpHasAPrivateOne(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{Unit: "u", Command: []string{"/bin/x"}})
	if !slices.Contains(args, "--property="+privateTmp) || slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, ":/tmp") }) {
		t.Errorf("args = %v", args)
	}
}

func TestAStopGraceIsSetOnlyWhenTheUnitHasOne(t *testing.T) {
	t.Parallel()
	stop := func(a string) bool { return strings.HasPrefix(a, "--property=TimeoutStopSec=") }

	without := UnitArgs(UnitSpec{Unit: "u", Command: []string{"/bin/x"}})
	with := UnitArgs(UnitSpec{Unit: "u", Command: []string{"/bin/x"}, Grace: 1500 * time.Millisecond})

	if slices.ContainsFunc(without, stop) || !slices.Contains(with, "--property=TimeoutStopSec=1500ms") {
		t.Errorf("without %v, with %v", without, with)
	}
}

func TestABuildUnitWaitsAndHasNoNetwork(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{Unit: "b", Workdir: "/s/b", Build: true, Command: []string{"/bin/b"}})
	if args[0] != "--wait" || slices.Contains(args, "--pipe") || !slices.Contains(args, "--property=PrivateNetwork=yes") {
		t.Errorf("args = %v", args)
	}
}

func TestASharedTmpTakesThePlaceOfAPrivateOne(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{Unit: "u", Tmp: "/s/sock/a/tmp", Command: []string{"/bin/x"}})
	for _, want := range []string{"--property=BindPaths=/s/sock/a/tmp:/tmp", "--property=BindPaths=/s/sock/a/tmp:/var/tmp"} {
		if !slices.Contains(args, want) {
			t.Errorf("no %s: %v", want, args)
		}
	}
	if slices.Contains(args, "--property="+privateTmp) {
		t.Errorf("a private /tmp too: %v", args)
	}
}

func TestBuilderCommandTakesOnlyValuesThatItChecks(t *testing.T) {
	t.Parallel()
	cache := &Command{Command: []string{"/bin/b", "--in={sample}", "{out}", "{name}", "{sha256}"}, Env: map[string]string{"NAME": "{name}"}}
	view := &Command{Command: []string{"/bin/r", "{src}", "{commit}"}}
	samples, work := "/s/projects/app/samples", "/s/projects/app/cache/.build/B1"
	sample, sum, commit := samples+"/fw.bin", strings.Repeat("ab", 32), strings.Repeat("c", 40)
	vars := func(sample, name, sum string) map[string]string {
		return map[string]string{VarSample: sample, VarName: name, VarSHA256: sum}
	}
	for name, tc := range map[string]struct {
		builder     string
		cache, view *Command
		vars        map[string]string
		argv        []string
	}{
		"the cache's builder":        {BuilderCache, cache, view, vars(sample, "fw.bin", sum), []string{"/bin/b", "--in=" + sample, work + "/out", "fw.bin", sum}},
		"a render's builder":         {BuilderView, cache, view, map[string]string{VarCommit: commit}, []string{"/bin/r", work + "/src", commit}},
		"a sample of another folder": {BuilderCache, cache, view, vars("/etc/shadow", "fw.bin", sum), nil},
		"a sample that goes up":      {BuilderCache, cache, view, vars(samples+"/../x", "fw.bin", sum), nil},
		"a name that is an option":   {BuilderCache, cache, view, vars(sample, "-rf", sum), nil},
		"a sum that is not hex":      {BuilderCache, cache, view, vars(sample, "fw.bin", "x"), nil},
		"a var of another builder":   {BuilderView, cache, view, map[string]string{VarCommit: commit, VarName: "fw.bin"}, nil},
		"a commit that is not hex":   {BuilderView, cache, view, map[string]string{VarCommit: "HEAD"}, nil},
		"a builder the kind lacks":   {BuilderView, cache, nil, map[string]string{VarCommit: commit}, nil},
		"a builder that is not one":  {"other", cache, view, nil, nil},
	} {
		c, values, err := BuilderCommand(tc.builder, tc.cache, tc.view, samples, work, tc.vars)
		if (err == nil) != (tc.argv != nil) {
			t.Errorf("%s: err = %v", name, err)
			continue
		}
		if err != nil {
			continue
		}
		if argv, _ := Expand(c.Command, c.Env, values, nil); !slices.Equal(argv, tc.argv) {
			t.Errorf("%s: argv %q", name, argv)
		}
	}
}

func TestLockableLeavesOutWhatSystemdWouldReadAsAList(t *testing.T) {
	t.Parallel()
	got := Lockable(quiet, "/w", []string{"/w/board", "/w/x:/etc", "/w/a b", "/w/a\rb", "/other", "/w/q\"x"})
	if !slices.Equal(got, []string{"/w/board"}) {
		t.Errorf("locked = %q", got)
	}
}

func TestRealDirRefusesALinkAFileAndAPathOutOfItsBase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub, link, file := filepath.Join(dir, "a", "b"), filepath.Join(dir, "link"), filepath.Join(dir, "file")
	if err := errors.Join(os.MkdirAll(sub, 0o700), os.Symlink(filepath.Join(dir, "a"), link), os.WriteFile(file, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, sub} {
		if err := RealDir(dir, p); err != nil {
			t.Errorf("folder %s: %v", p, err)
		}
	}
	for _, p := range []string{link, filepath.Join(link, "b"), file, filepath.Join(dir, "none"), filepath.Dir(dir), dir + "/a/../a"} {
		if RealDir(dir, p) == nil {
			t.Errorf("%s was taken", p)
		}
	}
}

// bindEnv is a session folder with a board and a link out of it, and the fake systemctl.
func bindEnv(t *testing.T) (ctl, fake, dir string) {
	t.Helper()
	root := t.TempDir()
	fake, dir = filepath.Join(root, "fake"), filepath.Join(root, "session")
	if err := errors.Join(os.MkdirAll(fake, 0o700), os.MkdirAll(filepath.Join(dir, "board"), 0o700), os.Symlink(root, filepath.Join(dir, "link"))); err != nil {
		t.Fatal(err)
	}
	return runnertest.Link(t, fake, "systemctl"), fake, dir
}

func TestEachBindFreezesTheSliceUntilItIsInPlace(t *testing.T) {
	t.Parallel()
	ctl, fake, dir := bindEnv(t)
	units := []string{"switchboard-s1.service", "switchboard-sidecar-s1-e.service"}

	errs := []error{
		Bind(quiet, ctl, units, dir, filepath.Join(dir, "board"), true),
		Bind(quiet, ctl, units, dir, filepath.Join(dir, "link", "session"), true),
		Bind(quiet, ctl, units, dir, filepath.Join(dir, "missing"), true),
		Bind(quiet, ctl, units, dir, "/etc", true),
		Bind(quiet, ctl, units, dir, dir+"/a/..", true),
	}

	if errs[0] != nil || errs[1] == nil || !strings.Contains(errs[1].Error(), "is under one") || errs[2] != nil || errs[3] == nil || errs[4] == nil {
		t.Errorf("binds = %v", errs)
	}
	for _, u := range units {
		b, err := os.ReadFile(filepath.Join(fake, u+".binds")) //nolint:gosec // G304: the test's own folder.
		if want := "bind --read-only -- " + u + " " + dir + "/board " + dir + "/board\n"; err != nil || string(b) != want {
			t.Errorf("%s: binds = %q, %v", u, b, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(fake, Slice+".freezer")) //nolint:gosec // G304: the test's own folder.
	if err != nil || string(b) != "freeze\nthaw\nfreeze\nthaw\nfreeze\nthaw\n" {
		t.Errorf("freezer = %q, %v", b, err)
	}
}

func TestABindIsRefusedUnlessTheUnitsOfTheSliceAreFrozen(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]string{"frozen state": Slice + ".freezer-state", "freeze": Slice + ".freezer-fails"} {
		ctl, fake, dir := bindEnv(t)
		if err := os.WriteFile(filepath.Join(fake, file), []byte("running"), 0o600); err != nil {
			t.Fatal(err)
		}

		err := Bind(quiet, ctl, []string{"switchboard-s1.service"}, dir, filepath.Join(dir, "board"), true)

		if err == nil {
			t.Errorf("%s: a bind went on while the units ran", name)
		}
		if _, err := os.Stat(filepath.Join(fake, "switchboard-s1.service.binds")); err == nil {
			t.Errorf("%s: systemctl bind ran", name)
		}
	}
}

// Units of one user must not reach each other's /proc/<pid>/root, so each has a PID namespace of its own.
func TestEachUnitHasItsOwnProcesses(t *testing.T) {
	t.Parallel()
	for _, build := range []bool{false, true} {
		args := UnitArgs(UnitSpec{Unit: "u", Build: build, Command: []string{"/bin/x"}})
		if !slices.Contains(args, "--property=PrivatePIDs=yes") {
			t.Errorf("build %v: no PrivatePIDs in %v", build, args)
		}
	}
}

// systemd-run fills in $NAME and ${NAME} of a command by default. A sample's name may hold one, and the gateway's own
// child processes get their arguments as they are.
func TestSystemdLeavesTheCommandAsItIs(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{Unit: "u", Command: []string{"/bin/x", "${HOME}.bin"}})
	if i := slices.Index(args, "--"); !slices.Contains(args[:i], "--expand-environment=no") {
		t.Errorf("systemd expands the command: %v", args)
	}
}

func TestThawSliceThawsOnlyASliceThatIsNotRunning(t *testing.T) {
	t.Parallel()
	for state, thaws := range map[string]bool{"frozen": true, "freezing": true, "running": false, "": false} {
		ctl, fake, _ := bindEnv(t)
		if err := os.WriteFile(filepath.Join(fake, Slice+".freezer-state"), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}

		err := ThawSlice(ctl)

		if _, serr := os.Stat(filepath.Join(fake, Slice+".freezer")); err != nil || (serr == nil) != thaws {
			t.Errorf("a slice that is %q: err %v, thawed %v, want %v", state, err, serr == nil, thaws)
		}
	}
	if err := ThawSlice("/no/such/systemctl"); err == nil {
		t.Error("ThawSlice hid the error of systemctl")
	}
}
