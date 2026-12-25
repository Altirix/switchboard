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
)

// saver is a capability whose end step reads the session's files in a pause, as the WIP commit does. It sends whether
// the session's server ran at that time.
type saver struct {
	pidFile string
	saved   chan bool
}

func (saver) Name() string { return "workspace" }

func (c saver) End(ctx context.Context, s *Session, _ string) error {
	return s.Paused(ctx, func(context.Context) error {
		c.saved <- serverRuns(c.pidFile)
		return nil
	})
}

// serverRuns reports whether the process in a pid file of the fake systemd-run runs.
func serverRuns(pidFile string) bool {
	b, _ := fs.ReadFile(os.DirFS(filepath.Dir(pidFile)), filepath.Base(pidFile))
	pid, err := strconv.Atoi(string(b))
	return err == nil && syscall.Kill(pid, 0) == nil
}

// crashed is a session whose gateway went away without its end path. Its server still runs on the runner.
type crashed struct {
	*env
	sid  string
	save saver
	opt  Options
}

// crashGateway opens a session on a shared runner, and then takes its gateway away.
func crashGateway(t *testing.T) *crashed {
	t.Helper()
	c := &crashed{save: saver{saved: make(chan bool, 1)}}
	var r *remotetest.Shared
	c.env = newEnv(t, func(cfg *Config, o *Options) {
		cfg.StateDir = shortDir(t)
		editKind(cfg, func(k *Kind) {
			k.Capabilities, k.Workspace, k.StopGrace = []string{"workspace"}, "scratch", conf.Duration(100*time.Millisecond)
		})
		c.save.pidFile = filepath.Join(withRunner(t, cfg), runner.SessionUnit("S0001")+".pid")
		o.Capabilities = workspaceFactory(&fakeCap{}, nil)
		c.opt = Options{Capabilities: workspaceFactory(c.save, nil)}
		// The test starts the runner itself, so that the runner outlives the gateway.
		v, _ := sharedRunners.LoadAndDelete(cfg.Runner.Socket)
		r = v.(*remotetest.Shared)
	})
	ctx, crash := context.WithCancel(t.Context())
	r.Start(t, func(_ context.Context, l net.Listener) error { return c.srv.ServeLocalRunner(ctx, l) })
	waitFor(t, "the runner's probe", func() bool { return c.srv.kinds["p"].main().seen.Load() != nil })
	c.sid = c.open()
	c.tool(c.sid, "whoami")
	crash()
	waitFor(t, "the runner's connection to go", func() bool { return !c.srv.Runners()[0].Connected })
	if !serverRuns(c.save.pidFile) {
		t.Fatal("the server did not outlive its gateway")
	}
	return c
}

// restart makes the next gateway on the same state folder, and recovers the session. The runner is not back yet.
func (c *crashed) restart(t *testing.T) *Server {
	t.Helper()
	srv := mustNew(t, c.cfg, c.opt)
	t.Cleanup(srv.Shutdown)
	if n, err := srv.Recover(); n != 1 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	select {
	case ran := <-c.save.saved:
		t.Fatalf("the save did not wait for the runner; the session's server ran: %v", ran)
	case <-time.After(200 * time.Millisecond):
	}
	return srv
}

// takeRunner lets the runner connect to srv.
func (c *crashed) takeRunner(t *testing.T, srv *Server) {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "unix", c.cfg.Runner.Socket)
	must(t, err)
	go func() { _ = srv.ServeLocalRunner(t.Context(), l) }()
}

func TestASaveAfterAGatewayCrashWaitsUntilTheRunnerStoppedTheServer(t *testing.T) {
	t.Parallel()
	c := crashGateway(t)
	srv := c.restart(t)

	c.takeRunner(t, srv)

	if ran := <-c.save.saved; ran {
		t.Error("the session's server ran during the save")
	}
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
	if ran := <-c.save.saved; ran {
		t.Error("the session's server ran during the save")
	}
}

func TestAnOrphanWhoseRunnerDoesNotComeBackInTimeIsParkedAndNotSaved(t *testing.T) {
	t.Parallel()
	c := crashGateway(t)
	srv := mustNew(t, c.cfg, c.opt)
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
	waitFor(t, "the refusal", func() bool { return strings.Contains(log.String(), "did not end the orphaned session") })

	e.srv.Shutdown()

	if _, err := os.Stat(dir); err != nil || len(save.saved) != 0 {
		t.Errorf("the session was saved, or its folder is gone: %v", err)
	}
}
