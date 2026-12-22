package gateway

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/remote/remotetest"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// sharedRunners are the shared runners that withRunner made, by the gateway's runner socket. newEnv starts each one
// once the gateway is made.
var sharedRunners sync.Map

// withRunner gives the gateway a shared runner that runs the fakes of systemd-run and systemctl. It gives the folder
// of the fakes' records.
func withRunner(t *testing.T, c *Config) string {
	t.Helper()
	return withRunnerKind(t, c, remote.Kind{User: "switchboard-server"})
}

// withRunnerKind is withRunner with the runner's kind "p", such as one with a cap.
func withRunnerKind(t *testing.T, c *Config, k remote.Kind) string {
	t.Helper()
	return withRunnerKinds(t, c, map[string]remote.Kind{"p": k})
}

// withRunnerKinds gives the gateway a shared runner with fake systemd tools for the named kinds. The runner's kinds
// get the commands of the gateway's kinds. It gives the folder where the fakes write their records.
func withRunnerKinds(t *testing.T, c *Config, kinds map[string]remote.Kind) string {
	t.Helper()
	for name, k := range kinds {
		kinds[name] = runnerCommands(k, c.Kinds[name])
	}
	r := remotetest.New(t, c.StateDir, kinds)
	c.Runner = &RunnerClient{Socket: r.Socket, TokenFile: r.TokenFile}
	sharedRunners.Store(r.Socket, r)
	return r.Fake
}

// startSharedRunner starts the shared runner of the gateway's config, if it has one, and waits until it has probed
// each kind.
func startSharedRunner(tb testing.TB, srv *Server) {
	tb.Helper()
	if srv.cfg.Runner == nil {
		return
	}
	r, ok := sharedRunners.Load(srv.cfg.Runner.Socket)
	if !ok {
		return // A runner that never connects.
	}
	r.(*remotetest.Shared).Start(tb, srv.ServeLocalRunner)
	waitFor(tb, "the runner's probes", func() bool {
		for _, k := range srv.kinds {
			for _, ep := range k.endpoints {
				if ep.seen.Load() == nil {
					return false
				}
			}
		}
		return true
	})
}

// runnerCommands gives the runner's kind k the commands of the gateway's kind, as the NixOS module does. So change
// a kind's commands before withRunner.
func runnerCommands(k remote.Kind, gk Kind) remote.Kind {
	k.Server, k.SharedTmp = gk.Server, gk.SharedTmp
	k.Endpoints, k.Sidecars = map[string]runner.Endpoint{}, maps.Clone(gk.Sidecars)
	for name, e := range gk.Endpoints {
		if e.Server != nil {
			k.Endpoints[name] = runner.Endpoint{Server: *e.Server}
		}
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
	if _, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","runner":{"socket":"r.sock","tokenFile":"/t"},"kinds":{"p":{"server":{"command":["/bin/x"]}}}}`)); err == nil || !strings.Contains(err.Error(), "absolute socket") {
		t.Errorf("relative socket: %v", err)
	}
	if _, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","runner":{"socket":"/r.sock"},"kinds":{"p":{"server":{"command":["/bin/x"]}}}}`)); err == nil || !strings.Contains(err.Error(), "tokenFile") {
		t.Errorf("no token file: %v", err)
	}
	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","runner":{"socket":"/r.sock","tokenFile":"/t"},"kinds":{"p":{"capabilities":["sidecars"],"server":{"command":["/bin/x"]},"sidecars":{"e":{"command":["/bin/e"]}}}}}`))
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

// slowLocker locks the file board of the work tree, then holds the start of the server until release.
type slowLocker struct{ locked, release chan struct{} }

func (slowLocker) Name() string { return "workspace" }

func (l slowLocker) Locked(_ context.Context, s *Session) []string {
	_ = os.WriteFile(filepath.Join(s.Workdir(), "board"), nil, 0o600)
	close(l.locked)
	<-l.release
	return []string{"board"}
}

func TestAPathOpenedWhileTheServerStartsIsWritable(t *testing.T) {
	t.Parallel()
	l := slowLocker{locked: make(chan struct{}), release: make(chan struct{})}
	var fake string
	e := newEnv(t, func(c *Config, o *Options) {
		c.StateDir = shortDir(t)
		editKind(c, func(k *Kind) { k.Capabilities, k.Workspace = []string{"workspace"}, "scratch" })
		o.Capabilities = workspaceFactory(l, nil)
		fake = withRunner(t, c)
	})
	sid := e.open()
	called := e.sendAsync(sid, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami"}}`)
	<-l.locked
	time.AfterFunc(50*time.Millisecond, func() { close(l.release) })

	s := e.srv.session(sid)
	must(t, s.WhileBound(func() error { return s.SetWritable(t.Context(), []string{"board"}, true) }))

	receive(t, called)
	if binds := readFile(t, filepath.Join(fake, runner.SessionUnit(sid)+".binds")); !strings.Contains(binds, "board") {
		t.Errorf("binds = %q, want board opened in the server's unit", binds)
	}
}
