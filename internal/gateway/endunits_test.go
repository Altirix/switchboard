package gateway

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/remote/remotetest"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// saver is a capability whose end step reads the session's files in a pause, as the WIP commit does. It sends whether
// a unit of the session ran at that time.
type saver struct {
	fake  string
	saved chan bool
}

func (saver) Name() string { return "workspace" }

func (c saver) End(ctx context.Context, s *Session, _ string) error {
	return s.Paused(ctx, func(context.Context) error {
		c.saved <- unitRuns(c.fake, runner.SessionUnit(s.id)) || unitRuns(c.fake, runner.SidecarUnit(s.id, "my-engine"))
		return nil
	})
}

// unitPid gives the process of a unit of the fake systemd-run, or 0.
func unitPid(fake, unit string) int {
	b, _ := fs.ReadFile(os.DirFS(fake), unit+".pid")
	pid, _ := strconv.Atoi(string(b))
	return pid
}

func unitRuns(fake, unit string) bool {
	pid := unitPid(fake, unit)
	return pid != 0 && syscall.Kill(pid, 0) == nil
}

// onRunner is a session with a server on a shared runner that the test can take away.
type onRunner struct {
	*env
	sid  string
	save saver
	// cut breaks the runner's connection, and its units run on, as after a kill of the gateway or of the runner.
	// stopRunner stops the runner as systemd does.
	cut, stopRunner func()
}

// openOnRunner opens a session whose gateway has the capability c, or else the saver.
func openOnRunner(t *testing.T, sidecars bool, c Capability) *onRunner {
	t.Helper()
	o := &onRunner{save: saver{saved: make(chan bool, 1)}}
	var r *remotetest.Shared
	o.env = newEnv(t, func(cfg *Config, opt *Options) {
		cfg.StateDir = shortDir(t)
		if sidecars {
			*cfg = sidecarConfig(t, testmcp.ModeSidecar)
		}
		editKind(cfg, func(k *Kind) {
			k.Capabilities, k.Workspace, k.StopGrace = append(k.Capabilities, "workspace"), "scratch", conf.Duration(100*time.Millisecond)
		})
		o.save.fake = withRunner(t, cfg)
		if c == nil {
			c = o.save
		}
		opt.Capabilities = workspaceFactory(c, nil)
		// The test starts the runner itself, so that it can take it away.
		v, _ := sharedRunners.LoadAndDelete(cfg.Runner.Socket)
		r = v.(*remotetest.Shared)
	})
	ctx, cut := context.WithCancel(t.Context())
	closed := make(chan struct{})
	o.stopRunner = r.Start(t, func(_ context.Context, l net.Listener) error {
		defer close(closed)
		return o.srv.ServeLocalRunner(ctx, l)
	})
	waitFor(t, "the runner's probe", func() bool { return o.srv.kinds["p"].main().seen.Load() != nil })
	o.sid = o.open()
	o.tool(o.sid, "whoami")
	o.cut = func() {
		cut()
		<-closed // The next listener can then take the socket's path.
		o.waitAway(t)
		if !unitRuns(o.save.fake, runner.SessionUnit(o.sid)) && !sidecars {
			t.Fatal("the server did not outlive the connection")
		}
	}
	return o
}

// waitAway waits until the gateway knows that the runner is gone.
func (o *onRunner) waitAway(t *testing.T) {
	t.Helper()
	waitFor(t, "the runner's connection to go", func() bool { return !o.srv.Runners()[0].Connected })
}

// noSave fails when the save does not wait.
func (o *onRunner) noSave(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case ran := <-o.save.saved:
		t.Fatalf("the save did not wait for the runner; a unit of the session ran: %v", ran)
	case <-time.After(within):
	}
}

// saveOfStopped waits for the save, and fails when a unit of the session ran during it.
func (o *onRunner) saveOfStopped(t *testing.T) {
	t.Helper()
	select {
	case ran := <-o.save.saved:
		if ran {
			t.Error("a unit of the session ran during the save")
		}
	case <-time.After(wait):
		t.Fatal("no save")
	}
}

// crashGateway opens a session on a shared runner, and then takes its gateway away.
func crashGateway(t *testing.T) *onRunner {
	t.Helper()
	o := openOnRunner(t, false, &fakeCap{})
	o.cut()
	return o
}

// restart makes the next gateway on the same state folder, and recovers the session. The runner is not back yet.
func (o *onRunner) restart(t *testing.T) *Server {
	t.Helper()
	srv := mustNew(t, o.cfg, Options{Capabilities: workspaceFactory(o.save, nil)})
	t.Cleanup(srv.Shutdown)
	if n, err := srv.Recover(); n != 1 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	o.noSave(t, 200*time.Millisecond)
	return srv
}

// takeRunner lets the runner connect to srv.
func (o *onRunner) takeRunner(t *testing.T, srv *Server) {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "unix", o.cfg.Runner.Socket)
	must(t, err)
	go func() { _ = srv.ServeLocalRunner(t.Context(), l) }()
}

func TestASaveAfterAGatewayCrashWaitsUntilTheRunnerStoppedTheServer(t *testing.T) {
	t.Parallel()
	c := crashGateway(t)
	srv := c.restart(t)

	c.takeRunner(t, srv)

	c.saveOfStopped(t)
	waitFor(t, "the session's folder to go", func() bool {
		_, err := os.Stat(filepath.Join(c.cfg.StateDir, "projects", "p", "sessions", c.sid))
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestAGatewayThatStopsBeforeTheRunnerIsBackLeavesTheSaveToItsNextStart(t *testing.T) {
	t.Parallel()
	c := crashGateway(t)

	c.restart(t).Shutdown()

	// restart fails when the next gateway does not find the session as an orphan again.
	srv := c.restart(t)
	c.takeRunner(t, srv)
	c.saveOfStopped(t)
}

func TestAnOrphanWhoseRunnerDoesNotComeBackInTimeIsParkedAndNotSaved(t *testing.T) {
	t.Parallel()
	c := crashGateway(t)
	srv := mustNew(t, c.cfg, Options{Capabilities: workspaceFactory(c.save, nil)})
	t.Cleanup(srv.Shutdown)
	base, timeUp := context.WithCancel(t.Context())
	srv.base = base
	_, err := srv.Recover()
	must(t, err)

	timeUp()

	waitFor(t, "the parked session", func() bool {
		info, err := srv.SessionByID(c.sid)
		return err == nil && info.State == StateParked && strings.Contains(info.Error, errRunnerAway.Error())
	})
	if len(c.save.saved) != 0 {
		t.Error("the save read the files without the runner")
	}
}

func TestAnOrphanThatTheRunnerDoesNotEndIsNotSaved(t *testing.T) {
	t.Parallel()
	log := &lockedLog{}
	save := saver{saved: make(chan bool, 1)}
	e := newEnv(t, func(c *Config, o *Options) {
		c.StateDir = shortDir(t)
		editKind(c, func(k *Kind) { k.Capabilities, k.Workspace = []string{"workspace"}, "scratch" })
		withRunner(t, c)
		o.Capabilities = workspaceFactory(save, nil)
		o.Log = slog.New(slog.NewTextHandler(log, nil))
	})
	// The runner refuses this id.
	dir := e.sessionDir("p", "S-99", map[string]string{"session.json": record(t, "S-99")})
	_, err := e.srv.Recover()
	must(t, err)
	waitFor(t, "the refusal", func() bool { return strings.Contains(log.String(), "did not end the session") })

	e.srv.Shutdown()

	if _, err := os.Stat(dir); err != nil || len(save.saved) != 0 {
		t.Errorf("the session was saved, or its folder is gone: %v", err)
	}
}

func TestASessionThatEndsAfterAKillOfTheRunnerIsSavedOnceItsUnitsStopped(t *testing.T) {
	t.Parallel()
	o := openOnRunner(t, false, nil)
	o.cut()

	go o.srv.session(o.sid).end("test")

	o.noSave(t, time.Second)
	o.takeRunner(t, o.srv)
	o.saveOfStopped(t)
}

func TestASessionWhoseServerEndedIsNotSavedWhileItsSidecarRuns(t *testing.T) {
	t.Parallel()
	o := openOnRunner(t, true, nil)
	must(t, syscall.Kill(unitPid(o.save.fake, runner.SessionUnit(o.sid)), syscall.SIGKILL))
	waitFor(t, "the broken session", func() bool { return o.srv.session(o.sid).State() == StateBroken })
	o.cut()

	go o.srv.session(o.sid).end("test")

	o.noSave(t, time.Second)
	o.takeRunner(t, o.srv)
	o.saveOfStopped(t)
}

// At a shutdown of the host, the runner stops first, and its units with it. The gateway then saves without it.
func TestAGatewaySavesWithoutARunnerThatStoppedItsUnits(t *testing.T) {
	t.Parallel()
	for name, sidecars := range map[string]bool{"server": false, "server and sidecar": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := openOnRunner(t, sidecars, nil)
			o.stopRunner()
			o.waitAway(t)

			o.srv.Shutdown()

			if len(o.save.saved) != 1 || <-o.save.saved {
				t.Error("no save, or a unit of the session ran during it")
			}
		})
	}
}

func TestASessionThatItsRunnerLostIsSavedWhenThatRunnerStopsLater(t *testing.T) {
	t.Parallel()
	o := openOnRunner(t, false, nil)
	o.cut()
	must(t, syscall.Kill(unitPid(o.save.fake, runner.SessionUnit(o.sid)), syscall.SIGKILL))
	o.takeRunner(t, o.srv)
	waitFor(t, "the broken session", func() bool { return o.srv.session(o.sid).State() == StateBroken })
	o.stopRunner()
	o.waitAway(t)

	o.srv.Shutdown()

	if len(o.save.saved) != 1 || <-o.save.saved {
		t.Error("no save, or a unit of the session ran during it")
	}
}

// breakingListener gives one connection, and cuts it as soon as it is open.
type breakingListener struct {
	net.Listener
	cut func()
}

func (l breakingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	l.cut()
	return c, err
}

// A network that comes back can break again at once. The runner still has the server, so the session goes on.
func TestASessionGoesOnWhenTheNewConnectionOfItsRunnerBreaksAtOnce(t *testing.T) {
	t.Parallel()
	o := openOnRunner(t, false, nil)
	o.cut()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "unix", o.cfg.Runner.Socket)
	must(t, err)
	ctx, cut := context.WithCancel(t.Context())
	defer cut()
	must(t, o.srv.ServeLocalRunner(ctx, breakingListener{l, cut}))
	waitFor(t, "the connection that breaks", func() bool {
		connects := o.srv.AuditTail(10, func(e AuditEntry) bool { return e.Action == "runner.connect" })
		return len(connects) == 2 && !o.srv.Runners()[0].Connected
	})

	o.takeRunner(t, o.srv)

	waitFor(t, "the runner", func() bool { return o.srv.Runners()[0].Connected })
	o.tool(o.sid, "whoami")
	if st := o.srv.session(o.sid).State(); st != StateBound {
		t.Errorf("the session is %s", st)
	}
}
