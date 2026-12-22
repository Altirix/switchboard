package remote

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testcmd"
)

// sessionDir makes the gateway's folders of session S1 of project app, with a repository folder in its work, and
// gives the session's folder.
func sessionDir(t *testing.T, r *rig) string {
	t.Helper()
	dir := filepath.Join(r.cfg.StateDir, "projects", "app", "sessions", "S1")
	must(t, os.MkdirAll(filepath.Join(dir, "work", "repo"), 0o700))
	return dir
}

func TestSharedSessionWorksInTheGatewaysSessionFolder(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	dir := sessionDir(t, r)
	req := sessionReq("web")
	req.Workdir = filepath.Join(dir, "work", "repo")

	p, err := r.start(req)
	must(t, err)
	w := whoami(t, p)

	if w.Dir != req.Workdir || w.Env["SWITCHBOARD_SAMPLES"] != filepath.Join(r.cfg.StateDir, "projects", "app", "samples") {
		t.Fatalf("dir %s, env %v: want the gateway's folder %s", w.Dir, w.Env, req.Workdir)
	}
	if args := strings.Join(r.unitArgs("switchboard-s1.service"), "\n"); !strings.Contains(args, filepath.Join("projects", "app", "samples")) {
		t.Errorf("the unit does not see the samples read only: %s", args)
	}
}

func TestSharedSessionWithoutTheGatewaysFolderIsRefused(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)

	if _, err := r.start(sessionReq("web")); err == nil {
		t.Fatal("a session without its folder started")
	}
}

func TestSharedSessionWithAWorkdirOutsideItsFolderIsRefused(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	req := sessionReq("web")
	req.Workdir = filepath.Join(r.cfg.StateDir, "projects", "app", "sessions", "S2", "work")

	if _, err := r.start(req); err == nil || !strings.Contains(err.Error(), "not inside the session folder") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunnerNotSharedRefusesAWorkdirAndLockedPaths(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	locked, workdir := sessionReq("web"), sessionReq("web")
	locked.Locked = []string{filepath.Join(r.cfg.StateDir, "sessions", "S1", "work", "a")}
	workdir.Workdir = filepath.Join(r.cfg.StateDir, "sessions", "S1", "work")

	for _, req := range []StartRequest{locked, workdir} {
		if _, err := r.start(req); err == nil || !strings.Contains(err.Error(), "only a shared runner") {
			t.Errorf("err = %v", err)
		}
	}
}

func TestBindLocksAPathInEachLiveUnitOfTheSession(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	dir := sessionDir(t, r)
	_, err := r.start(sessionReq("web"))
	must(t, err)
	path := filepath.Join(dir, "work", "repo")

	must(t, r.client.Bind(ctx(t), BindRequest{Session: "S1", Path: path, ReadOnly: true}))

	b, err := os.ReadFile(filepath.Join(r.fake, "switchboard-s1.service.binds"))
	if err != nil || strings.TrimSpace(string(b)) != "bind --read-only -- switchboard-s1.service "+path+" "+path {
		t.Errorf("binds %q, %v", b, err)
	}
}

func TestBindOfASessionWithoutUnitsDoesNothing(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)

	must(t, r.client.Bind(ctx(t), BindRequest{Session: "S9", Path: "/x/y", ReadOnly: true}))

	if exists(filepath.Join(r.fake, "switchboard-s9.service.binds")) {
		t.Error("the runner bound a path of a session that does not run")
	}
}

func TestBindWithABadSessionIDIsRefused(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)

	if err := r.client.Bind(ctx(t), BindRequest{Session: "../S1", Path: "/x/y"}); err == nil {
		t.Fatal("the runner took a bind of a bad session id")
	}
}

func TestBindOfAPathOutsideTheSessionIsRefused(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	_, err := r.start(sessionReq("web"))
	must(t, err)

	if err := r.client.Bind(ctx(t), BindRequest{Session: "S1", Path: r.cfg.StateDir, ReadOnly: true}); err == nil {
		t.Fatal("the runner bound a path outside the session")
	}
}

func TestRunnerNotSharedOffersNoBindOrBuild(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	errBind := r.client.Bind(ctx(t), BindRequest{Session: "S1", Path: "/x/y"})
	_, errBuild := r.client.Build(ctx(t), BuildRequest{Kind: "web", Project: "app", ID: "B1", Builder: runner.BuilderView})

	if errBind == nil || errBuild == nil {
		t.Fatalf("bind %v, build %v", errBind, errBuild)
	}
}

// buildRig is a shared runner whose kind "web" has a cache builder that writes a file and a view builder that ends
// with code 3. It gives the folder of build B1 of project app.
func buildRig(t *testing.T) (*rig, string) {
	t.Helper()
	r := newSharedRig(t, func(c *Config) {
		k := c.Kinds["web"]
		k.Cache = &Command{Command: testcmd.Command(t, "write", "$OUT/a", "built\n"), Env: map[string]string{"OUT": "{out}"}}
		k.View = &Command{Command: testcmd.Command(t, "exit", "3")}
		c.Kinds["web"] = k
	})
	work := runner.BuildDir(filepath.Join(r.cfg.StateDir, "projects", "app"), "B1")
	must(t, os.MkdirAll(filepath.Join(work, "out"), 0o700))
	return r, work
}

func TestBuildRunsTheKindsBuilderInItsFolder(t *testing.T) {
	t.Parallel()
	r, work := buildRig(t)
	sample := filepath.Join(r.cfg.StateDir, "projects", "app", "samples", "a.bin")

	code, err := r.client.Build(ctx(t), BuildRequest{Kind: "web", Project: "app", ID: "B1", Builder: runner.BuilderCache, Vars: map[string]string{
		runner.VarSample: sample, runner.VarName: "a.bin", runner.VarSHA256: strings.Repeat("a", 64),
	}})

	must(t, err)
	b, err := os.ReadFile(filepath.Join(work, "out", "a")) //nolint:gosec // G304: a file in the test's folder.
	if code != 0 || err != nil || string(b) != "built\n" {
		t.Errorf("code %d, the build's file = %q, %v", code, b, err)
	}
}

func TestBuildGivesTheBuildersExitCode(t *testing.T) {
	t.Parallel()
	r, _ := buildRig(t)

	code, err := r.client.Build(ctx(t), BuildRequest{
		Kind: "web", Project: "app", ID: "B1", Builder: runner.BuilderView,
		Vars: map[string]string{runner.VarCommit: strings.Repeat("c", 40)},
	})

	if err != nil || code != 3 {
		t.Errorf("code %d, err %v", code, err)
	}
}

func TestBuildThatTheRunnerCannotRunIsRefused(t *testing.T) {
	t.Parallel()
	r, _ := buildRig(t)
	view := map[string]string{runner.VarCommit: strings.Repeat("c", 40)}
	for name, req := range map[string]BuildRequest{
		"unknown kind":       {Kind: "none", Project: "app", ID: "B1", Builder: runner.BuilderView, Vars: view},
		"bad project":        {Kind: "web", Project: "App", ID: "B1", Builder: runner.BuilderView, Vars: view},
		"no build folder":    {Kind: "web", Project: "app", ID: "B2", Builder: runner.BuilderView, Vars: view},
		"sample outside":     {Kind: "web", Project: "app", ID: "B1", Builder: runner.BuilderCache, Vars: map[string]string{runner.VarSample: "/etc/passwd", runner.VarName: "a", runner.VarSHA256: strings.Repeat("a", 64)}},
		"builder not known":  {Kind: "web", Project: "app", ID: "B1", Builder: "deploy", Vars: view},
		"view without vars":  {Kind: "web", Project: "app", ID: "B1", Builder: runner.BuilderView},
		"no build id at all": {Kind: "web", Project: "app", Builder: runner.BuilderView, Vars: view},
	} {
		if _, err := r.client.Build(ctx(t), req); err == nil {
			t.Errorf("%s: the runner ran the build", name)
		}
	}
}

func TestSharedRunnerRefusesAGatewayThatRunsAsTheUserOfAKind(t *testing.T) {
	t.Parallel()
	me, err := user.Current()
	must(t, err)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx(t), "unix", filepath.Join(shortDir(t), "gw.sock"))
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var d net.Dialer
	c, err := d.DialContext(ctx(t), "unix", ln.Addr().String())
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	agent := func(user string) *Agent { return &Agent{cfg: Config{Kinds: map[string]Kind{"web": {User: user}}}} }

	errSame := agent(me.Username).checkGatewayUser(c)
	errOther := agent("no-such-user-x").checkGatewayUser(c)

	if errSame == nil || !strings.Contains(errSame.Error(), "the gateway's user") || errOther != nil {
		t.Errorf("same user: %v, other user: %v", errSame, errOther)
	}
}

func TestProjectNameGivesOnlyAName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{"app": true, "a-1": true, "App": false, "../app": false, "": false, "-app": false} {
		got, ok := projectName(in)
		if ok != want || (ok && got != in) || (!ok && got != "") {
			t.Errorf("projectName(%q) = %q, %v", in, got, ok)
		}
	}
}

func TestSessionOfAProjectThatIsNotANameIsRefused(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	req := sessionReq("web")
	req.Project = "../app"

	_, err := r.agent.newSession(req)

	if err == nil || err.Error() != `project "../app" is not a name` {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(r.cfg.StateDir, "app")); !os.IsNotExist(statErr) {
		t.Errorf("a folder outside the projects was made: %v", statErr)
	}
}

func TestSessionOfARunnerNotSharedMakesItsOwnWorkFolder(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	s, err := r.agent.newSession(sessionReq("web"))

	must(t, err)
	want := filepath.Join(r.cfg.StateDir, "sessions", "S1", "work")
	if fi, err := os.Stat(want); err != nil || !fi.IsDir() || s.work() != want {
		t.Errorf("work %s, stat %v: want the folder %s", s.work(), err, want)
	}
}

func TestSharedSessionRefusesALinkAsItsNextWorkdir(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	dir := sessionDir(t, r)
	req := sessionReq("web")
	req.Workdir = filepath.Join(dir, "work", "repo")
	_, err := r.start(req)
	must(t, err)
	// A unit of the session plants a link in the session's folder.
	must(t, os.Symlink(t.TempDir(), filepath.Join(dir, "work", "link")))
	again := sessionReq("web")
	again.Workdir = filepath.Join(dir, "work", "link")

	if _, err := r.start(again); err == nil || !strings.Contains(err.Error(), "goes through a symlink") {
		t.Fatalf("err = %v, want a refusal of the link", err)
	}
}

func TestARunningSessionIsNotStartedForAnotherProject(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	dir := sessionDir(t, r)
	req := sessionReq("web")
	req.Workdir = filepath.Join(dir, "work", "repo")
	_, err := r.start(req)
	must(t, err)
	other := sessionReq("web")
	other.Project = "other"

	if _, err := r.start(other); err == nil || !strings.Contains(err.Error(), "session S1 runs already, for another kind, project or endpoint") {
		t.Fatalf("err = %v", err)
	}
}

// freezes gives what the fake systemctl froze and thawed of a unit, such as "freeze thaw".
func freezes(r *rig, unit string) string {
	b, _ := fs.ReadFile(os.DirFS(r.fake), unit+".freezer")
	return strings.Join(strings.Fields(string(b)), " ")
}

func TestThePausedUnitsStandStillOnlyWhileTheGatewayReads(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	_, err := r.start(sessionReq("web"))
	must(t, err)
	during := ""

	err = r.client.Paused(ctx(t), "S1", func(context.Context) error {
		during = freezes(r, "switchboard-s1.service")
		return nil
	})

	must(t, err)
	if after := freezes(r, "switchboard-s1.service"); during != "freeze" || after != "freeze thaw" {
		t.Errorf("during the pause %q, after it %q", during, after)
	}
}

func TestAPauseOfASessionThatDoesNotFreezeReadsNothing(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	_, err := r.start(sessionReq("web"))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(r.fake, "switchboard-s1.service.freezer-state"), []byte("running"), 0o600))
	short, cancel := context.WithTimeout(ctx(t), 100*time.Millisecond)
	defer cancel()
	ran := false

	err = r.client.Paused(short, "S1", func(context.Context) error { ran = true; return nil })

	if err == nil || ran {
		t.Fatalf("the gateway read the files of a session that runs: err %v", err)
	}
	waitFor(t, "the unit to go on", func() bool { return strings.HasSuffix(freezes(r, "switchboard-s1.service"), "thaw") })
}

func TestThePauseBreaksWhenTheSessionEnds(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	_, err := r.start(sessionReq("web"))
	must(t, err)

	err = r.client.Paused(ctx(t), "S1", func(paused context.Context) error {
		must(t, r.client.End(context.WithoutCancel(paused), EndRequest{Session: "S1", Remove: true}))
		<-paused.Done()
		return nil
	})

	if !errors.Is(err, errPauseBroke) {
		t.Fatalf("err = %v, want errPauseBroke", err)
	}
}

func TestNoUnitStartsInAPause(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	sessionDir(t, r)
	first, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)
	whoami(t, first.Process)
	first.Lose()
	waitFor(t, "the first server to end", func() bool { return !runsServer(r.agent) })
	started := make(chan error, 1)

	err = r.client.Paused(ctx(t), "S1", func(paused context.Context) error {
		go func() {
			_, err := r.client.Start(context.WithoutCancel(paused), sessionReq("web"), child.Spec{})
			started <- err
		}()
		select {
		case err := <-started:
			t.Errorf("a server started while the gateway read the files: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
		return nil
	})

	must(t, err)
	must(t, <-started)
}

func TestAPauseOfASessionThatTheRunnerDoesNotHaveRuns(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)
	failed := errors.New("git failed")

	err := r.client.Paused(ctx(t), "S9", func(context.Context) error { return failed })

	if !errors.Is(err, failed) || errors.Is(err, errPauseBroke) {
		t.Fatalf("err = %v, want only the error of the read", err)
	}
}

func TestAPauseWithABadSessionIDIsRefused(t *testing.T) {
	t.Parallel()
	r := newSharedRig(t, nil)

	if err := r.client.Paused(ctx(t), "../S1", func(context.Context) error { return nil }); err == nil {
		t.Fatal("the runner took a pause of a bad session id")
	}
}
