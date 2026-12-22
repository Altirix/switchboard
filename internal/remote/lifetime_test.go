package remote

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testcmd"
)

// These tests are about the end of units: no unit outlives its session or the runner, and no late stop hits another.

func TestAServerThatWritesWhileNoStreamTakesItEndsAfterTheGrace(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *Config) {
		c.ReconnectGrace = conf.Duration(50 * time.Millisecond)
		k := c.Kinds["web"]
		k.Server = Command{Command: testcmd.Command(t, "flood")}
		c.Kinds["web"] = k
	})
	_, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)

	_ = r.client.Close()

	waitFor(t, "the unit to be released", func() bool { return !runsServer(r.agent) })
}

func TestAServerWhoseStreamBrokeEndsAfterTheGrace(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *Config) { c.ReconnectGrace = conf.Duration(50 * time.Millisecond) })
	hdr, err := json.Marshal(sessionReq("web"))
	must(t, err)
	bodyR, bodyW := io.Pipe()
	req, err := http.NewRequestWithContext(ctx(t), http.MethodPost, "http://runner"+PathStart, bodyR)
	must(t, err)
	req.Header.Set(HeaderStart, string(hdr))
	resp, err := r.client.cc.RoundTrip(req)
	must(t, err)
	defer func() { _ = resp.Body.Close() }()
	if !runsServer(r.agent) {
		t.Fatal("the server does not run")
	}

	_ = bodyW.CloseWithError(errors.New("the stream breaks")) // The connection to the gateway stays.

	waitFor(t, "the server to end", func() bool { return !runsServer(r.agent) })
}

func TestTheLostStreamOfAnEndedServerDoesNotStopTheNextServer(t *testing.T) {
	t.Parallel()
	const grace = 500 * time.Millisecond
	r := newRig(t, func(c *Config) { c.ReconnectGrace = conf.Duration(grace) })
	first, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)
	whoami(t, first.Process)
	first.Lose()
	<-first.Done() // It has sent the kill.
	waitFor(t, "the first server to end", func() bool { return !runsServer(r.agent) })

	next, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)

	select {
	case <-next.Done():
		t.Fatal("the grace of the first server's stream stopped the next server")
	case <-time.After(2 * grace):
	}
}

func TestRunnerThatStopsWhileTheGatewayIsAwayStopsItsServers(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)
	must(t, r.ln.Close())
	_ = r.client.Close()
	waitFor(t, "the runner to wait for the gateway", func() bool {
		r.agent.mu.Lock()
		defer r.agent.mu.Unlock()
		return r.agent.lost != nil
	})

	r.stop()

	if runsServer(r.agent) {
		t.Fatal("the runner stopped, but its server runs on")
	}
}

func TestEndWithRemoveStopsAServerThatStillRuns(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	must(t, r.client.End(ctx(t), EndRequest{Session: "S1", Remove: true}))

	if runsServer(r.agent) {
		t.Fatal("the server outlives its session's folders")
	}
}

func TestAProbeWaitsForTheEndOfTheLastOne(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	probe := StartRequest{Kind: "web", Probe: true}
	first, err := r.client.Start(ctx(t), probe, child.Spec{})
	must(t, err)
	whoami(t, first.Process)
	pid := filepath.Join(r.fake, "switchboard-probe-web.service.pid")
	must(t, os.Rename(pid, pid+".later")) // The first stop misses the unit, so it is still there for the next probe.
	client := r.reconnect()
	waitFor(t, "a stop that misses", func() bool { return strings.Contains(r.logs.String(), "cannot stop the unit") })
	must(t, os.Rename(pid+".later", pid))

	next, err := client.Start(ctx(t), probe, child.Spec{})

	must(t, err)
	whoami(t, next.Process)
}

// startBuild starts build B1 of project app, whose builder runs until a signal ends it, and waits for its unit. ended
// gets a value when the gateway's call returns. cancel cancels that call.
func startBuild(t *testing.T) (r *rig, ended <-chan struct{}, cancel func()) {
	t.Helper()
	r = newSharedRig(t, func(c *Config) {
		k := c.Kinds["web"]
		k.View = &Command{Command: testcmd.Command(t, "wait")}
		c.Kinds["web"] = k
	})
	must(t, os.MkdirAll(runner.BuildDir(filepath.Join(r.cfg.StateDir, "projects", "app"), "B1"), 0o700))
	c, cancel := context.WithCancel(ctx(t))
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.client.Build(c, BuildRequest{
			Kind: "web", Project: "app", ID: "B1", Builder: runner.BuilderView,
			Vars: map[string]string{runner.VarCommit: strings.Repeat("c", 40)},
		})
	}()
	waitFor(t, "the build's unit", func() bool { return exists(buildPID(r)) })
	return r, done, cancel
}

// buildPID is the fake's record of the process of build B1.
func buildPID(r *rig) string { return filepath.Join(r.fake, "switchboard-build-b1.service.pid") }

func runsBuild(r *rig) bool {
	_, ok := r.agent.own("switchboard-build-b1.service")
	return ok
}

func TestRunnerThatStopsEndsABuild(t *testing.T) {
	t.Parallel()
	r, _, _ := startBuild(t)

	r.stop()

	if runsBuild(r) {
		t.Fatal("the build outlives the runner")
	}
}

// systemd may not know a unit yet when the first signal comes: the runner sends it again.
func TestACancelledBuildEndsWhenTheFirstSignalMissesIt(t *testing.T) {
	t.Parallel()
	r, ended, cancel := startBuild(t)
	must(t, os.Rename(buildPID(r), buildPID(r)+".later")) // The fake systemctl does not find the unit now.

	cancel()
	<-ended
	waitFor(t, "a signal that misses", func() bool { return strings.Contains(r.logs.String(), "cannot signal the unit") })
	must(t, os.Rename(buildPID(r)+".later", buildPID(r)))

	waitFor(t, "the build to end", func() bool { return !runsBuild(r) })
}
