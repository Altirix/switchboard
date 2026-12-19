package gateway

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// withRunner gives the gateway a runner that runs the fakes of systemd-run and systemctl. It gives the folder of
// the fakes' records.
func withRunner(t *testing.T, c *Config) string {
	t.Helper()
	return withRunnerKind(t, c, runner.Kind{User: "switchboard-server"})
}

// withRunnerKind is withRunner with the runner's kind "p", such as one with a cap. The gateway gets the same cap.
func withRunnerKind(t *testing.T, c *Config, k runner.Kind) string {
	t.Helper()
	return withRunnerKinds(t, c, map[string]runner.Kind{"p": k})
}

// withRunnerKinds starts a runner with fake systemd tools for the named kinds, with each kind's limits as its cap. It
// gives the folder where the fakes write their arguments.
func withRunnerKinds(t *testing.T, c *Config, kinds map[string]runner.Kind) string {
	t.Helper()
	dir := shortDir(t)
	fake := filepath.Join(dir, "fake")
	must(t, os.MkdirAll(fake, 0o700))
	run, ctl := runnertest.Link(t, fake, "systemd-run"), runnertest.Link(t, fake, "systemctl")
	for name, k := range kinds {
		kinds[name] = runnerCommands(k, c.Kinds[name])
	}
	rc := runner.Config{
		Socket: filepath.Join(dir, "r.sock"), StateDir: c.StateDir, Group: "switchboard", SystemdRun: run, Systemctl: ctl,
		Kinds: kinds,
	}
	l, err := runner.Listen(context.Background(), rc, os.Getuid(), nil)
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = runner.NewServer(rc, slog.New(slog.DiscardHandler)).Serve(l) }()
	caps := map[string]RunnerCap{}
	for name, k := range kinds {
		caps[name] = RunnerCap{MemoryMax: k.MemoryMax, TasksMax: k.TasksMax}
	}
	c.Runner = &RunnerClient{Socket: rc.Socket, Caps: caps}
	must(t, c.Runner.complete())
	return fake
}

// runnerCommands gives the runner's kind k the commands of the gateway's kind, as the NixOS module does. So change
// a kind's commands before withRunner.
func runnerCommands(k runner.Kind, gk Kind) runner.Kind {
	k.Server = runner.Command(gk.Server)
	k.Endpoints, k.Sidecars = map[string]runner.Endpoint{}, map[string]runner.Command{}
	for name, e := range gk.Endpoints {
		if e.Server != nil {
			k.Endpoints[name] = runner.Endpoint{Server: runner.Command(*e.Server)}
		}
	}
	for name, sc := range gk.Sidecars {
		k.Sidecars[name] = runner.Command{Command: sc.Command, Env: sc.Env}
	}
	return k
}

func TestRunnerStartsTheProbeAndEachSession(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, _ *Options) {
		c.StateDir = shortDir(t)
		fake = withRunner(t, c)
	})
	if _, err := os.Stat(filepath.Join(fake, "switchboard-probe-p.service.args")); err != nil {
		t.Fatalf("the probe did not go through the runner: %v", err)
	}
	sid := e.open()
	w := decode[testmcp.Whoami](t, e.tool(sid, "whoami"))
	if w.Dir != e.srv.session(sid).Workdir() || w.Env["SWITCHBOARD_SESSION"] != sid {
		t.Fatalf("whoami = %+v", w)
	}
	args, err := os.ReadFile(filepath.Join(fake, "switchboard-"+strings.ToLower(sid)+".service.args")) //nolint:gosec // G304: a test folder.
	must(t, err)
	if !strings.Contains(string(args), "--property=BindPaths="+e.srv.session(sid).Dir()) {
		t.Fatalf("args = %s", args)
	}
	// A restart stops the unit through the runner and starts a new one.
	text(t, e.tool(sid, "workspace_restart"))
	if w2 := decode[testmcp.Whoami](t, e.tool(sid, "whoami")); w2.Inits != 1 {
		t.Fatalf("after restart = %+v", w2)
	}
	e.do("DELETE", sid, "")
	waitFor(t, "the session to end", func() bool { return e.srv.session(sid) == nil })
}

// At the limit of the runner's slice, the kernel kills a process in the slice. The session of a killed server breaks
// as after any crash, and a restart gives it a new unit.
func TestAServerKilledInItsUnitBreaksTheSession(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, _ *Options) {
		c.StateDir = shortDir(t)
		fake = withRunner(t, c)
	})
	sid := e.open()
	e.tool(sid, "whoami")
	pid, err := strconv.Atoi(readFile(t, filepath.Join(fake, runner.SessionUnit(sid)+".pid")))
	must(t, err)

	must(t, syscall.Kill(pid, syscall.SIGKILL))

	s := e.srv.session(sid)
	waitFor(t, "the broken state", func() bool { return s.State() == StateBroken })
	if m := e.tool(sid, "whoami"); m.Error == nil || m.Error.Code != CodeServerStopped {
		t.Fatalf("after the kill = %+v", m)
	}
	text(t, e.tool(sid, "workspace_restart"))
	if w := decode[testmcp.Whoami](t, e.tool(sid, "whoami")); w.Inits != 1 {
		t.Fatalf("after restart = %+v", w)
	}
}

func TestRunnerConfig(t *testing.T) {
	t.Parallel()
	if _, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","runner":{"socket":"r.sock"},"kinds":{"p":{"server":{"command":["/bin/x"]}}}}`)); err == nil || !strings.Contains(err.Error(), "absolute socket") {
		t.Errorf("relative socket: %v", err)
	}
	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","runner":{"socket":"/r.sock"},"kinds":{"p":{"capabilities":["sidecars"],"server":{"command":["/bin/x"]},"sidecars":{"e":{"command":["/bin/e"]}}}}}`))
	if err != nil {
		t.Errorf("sidecars with the runner: %v", err)
	}
}

func TestRunnerStartsEachSidecarInAUnitOfItsOwn(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, _ *Options) {
		*c = sidecarConfig(t, testmcp.ModeSidecar)
		fake = withRunner(t, c)
	})
	if _, err := os.Stat(filepath.Join(fake, "switchboard-sidecar-probe-p-my-engine.service.args")); err != nil {
		t.Fatalf("the probe's sidecar did not go through the runner: %v", err)
	}
	sid := e.open()
	sock := decode[testmcp.Whoami](t, e.tool(sid, "whoami")).Env["SWITCHBOARD_ENGINE"]
	unit := runner.SidecarUnit(sid, "my-engine")

	args := readFile(t, filepath.Join(fake, unit+".args"))
	server := readFile(t, filepath.Join(fake, runner.SessionUnit(sid)+".args"))
	for name, a := range map[string]string{"sidecar": args, "server": server} {
		if !strings.Contains(a, "--property=BindPaths="+filepath.Dir(sock)) || !strings.Contains(a, "--property=User=switchboard-server") {
			t.Errorf("the %s unit does not get the socket folder and the kind's user: %s", name, a)
		}
	}
	if fi, err := os.Stat(filepath.Dir(sock)); err != nil || fi.Mode().Perm() != 0o770 || fi.Mode()&os.ModeSticky == 0 {
		t.Errorf("the socket folder is not shared with the units' group: %v, %v", fi.Mode(), err)
	}
	if dial := text(t, e.call(sid, "tools/call", `{"name":"dial","arguments":{"path":`+quote(sock)+`}}`)); !strings.HasPrefix(dial, "sidecar ") {
		t.Fatalf("the server cannot reach the sidecar: %q", dial)
	}

	s := e.srv.session(sid)
	writeFile(t, filepath.Join(s.Workdir(), "board"), "x")
	must(t, s.SetWritable(t.Context(), []string{"board"}, false))
	for _, u := range []string{runner.SessionUnit(sid), unit} {
		if binds := readFile(t, filepath.Join(fake, u+".binds")); !strings.Contains(binds, "--read-only") {
			t.Errorf("%s: binds = %q", u, binds)
		}
	}

	e.do("DELETE", sid, "")
	pid, err := strconv.Atoi(readFile(t, filepath.Join(fake, unit+".pid")))
	must(t, err)
	waitFor(t, "the sidecar's unit to stop", func() bool { return syscall.Kill(pid, 0) != nil })
}

func readFile(tb testing.TB, path string) string {
	tb.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a test folder.
	must(tb, err)
	return string(b)
}
