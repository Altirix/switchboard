package remote

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestRunnerSaysWhoItIsAndWhatItOffers(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(c *Config) {
		k := c.Kinds["web"]
		k.Sidecars = map[string]runner.Sidecar{"display": {Command: []string{"/bin/display"}}, "audio": {Command: []string{"/bin/audio"}}}
		c.Kinds["web"] = k
	})

	if r.client == nil {
		t.Fatal("the gateway did not let the runner in")
	}
	offer := r.hello.Kinds["web"]
	if r.hello.Name != "web" || r.hello.Protocol != Protocol || r.hello.Version != "test" || r.hello.Grace != DefaultGrace {
		t.Fatalf("hello = %+v", r.hello)
	}
	if offer.Cap.MemoryMax != 1<<30 || offer.Cap.TasksMax != 64 || !slices.Equal(offer.Sidecars, []string{"audio", "display"}) {
		t.Fatalf("offer = %+v", offer)
	}
}

func TestSessionServerRunsInTheRunnersOwnFolders(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	p, err := r.start(sessionReq("web"))
	must(t, err)
	w := whoami(t, p)

	work := filepath.Join(r.cfg.StateDir, "sessions", "S1", "work")
	if w.Dir != work || w.Env["SWITCHBOARD_WORK"] != work || w.Env["SWITCHBOARD_WORKDIR"] != work {
		t.Fatalf("dir %s, env %v: want the runner's folder %s", w.Dir, w.Env, work)
	}
	if w.Env["SWITCHBOARD_WHO"] != "app/S1" || w.Env["SWITCHBOARD_CLIENT"] != "agent" || w.Env["SWITCHBOARD_PROBE"] != "" {
		t.Fatalf("env = %v", w.Env)
	}
}

func TestASessionWithoutSidecarsHasNoSocketFolder(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	_, err := r.start(sessionReq("web"))
	must(t, err)

	if exists(filepath.Join(r.cfg.StateDir, "sock", "S1")) {
		t.Error("the runner made a socket folder for a kind without sidecars")
	}
}

func TestProbeRunsInAFolderOfItsOwnThatGoesWithIt(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	p, err := r.start(StartRequest{Kind: "web", Probe: true})
	must(t, err)
	w := whoami(t, p)
	p.Stop(wait)

	probe := filepath.Join(r.cfg.StateDir, "probe", "web")
	if w.Dir != filepath.Join(probe, "work") || w.Env["SWITCHBOARD_PROBE"] != "1" {
		t.Fatalf("dir %s, env %v", w.Dir, w.Env)
	}
	waitFor(t, "the probe's folder to go", func() bool { return !exists(probe) })
}

func TestStartThatHoldsACommandIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	req, err := http.NewRequestWithContext(ctx(t), http.MethodPost, "http://runner"+PathStart, http.NoBody)
	must(t, err)
	req.Header.Set(HeaderStart, `{"kind":"web","project":"app","session":"S1","command":["/bin/sh","-c","id"]}`)

	resp, err := r.client.cc.RoundTrip(req)

	must(t, err)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}
	if exists(filepath.Join(r.fake, "switchboard-s1.service.args")) {
		t.Fatal("the runner started a unit")
	}
}

func TestStartOfAKindThatTheRunnerDoesNotOfferIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	_, err := r.start(sessionReq("other"))

	if err == nil || !strings.Contains(err.Error(), "not in the runner's config") {
		t.Fatalf("err = %v", err)
	}
}

func TestOwnerLimitsApplyBelowTheCapAndTheCapWinsAbove(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		owner      int64
		wantMemory string
	}{
		{"below the cap", 512 << 20, "--property=MemoryMax=536870912"},
		{"above the cap", 4 << 30, "--property=MemoryMax=1073741824"},
		{"not set", 0, "--property=MemoryMax=1073741824"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil)
			req := sessionReq("web")
			req.Limits.MemoryMax = tc.owner

			p, err := r.start(req)
			must(t, err)
			whoami(t, p)

			if args := r.unitArgs("switchboard-s1.service"); !slices.Contains(args, tc.wantMemory) {
				t.Fatalf("args = %v, want %s", args, tc.wantMemory)
			}
		})
	}
}

func TestSignalOfAUnitThatTheRunnerDidNotStartIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	err := r.client.Signal(ctx(t), "switchboard-other.service", "KILL")

	if err == nil || !strings.Contains(err.Error(), errNoUnit.Error()) {
		t.Fatalf("err = %v", err)
	}
}

func TestSignalOtherThanTermOrKillIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	err = r.client.Signal(ctx(t), "switchboard-s1.service", "HUP")

	if err == nil || !strings.Contains(err.Error(), "TERM or KILL") {
		t.Fatalf("err = %v", err)
	}
}

func TestStopReleasesTheUnit(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	p.Stop(wait)

	waitFor(t, "the unit to be released", func() bool { return !runsServer(r.agent) })
}

func TestKillEndsAServerThatIgnoresItsInputAndTerm(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *Config) { c.Kinds["web"].Server.Env[testmcp.EnvVar] = testmcp.ModeStubborn })
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	p.Stop(0)

	waitFor(t, "the unit to be released", func() bool { return !runsServer(r.agent) })
}

func TestUsageReadsTheUnitsCgroup(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	root := t.TempDir()
	r.agent.CgroupRoot = root
	cg := filepath.Join(root, "switchboard-s1.service")
	must(t, os.MkdirAll(cg, 0o700))
	must(t, os.WriteFile(filepath.Join(cg, "memory.current"), []byte("4096\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(cg, "cpu.stat"), []byte("usage_usec 1500000\n"), 0o600))
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	u, err := p.Usage()

	must(t, err)
	if u.Memory != 4096 || u.CPU.Milliseconds() != 1500 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestUsageOfAUnitThatTheRunnerDidNotStartIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	_, err := r.client.Usage(ctx(t), "switchboard-other.service")

	if err == nil || !strings.Contains(err.Error(), errNoUnit.Error()) {
		t.Fatalf("err = %v", err)
	}
}

func TestUsageWithoutACgroupIsAnError(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.agent.CgroupRoot = t.TempDir()
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	_, err = p.Usage()

	if err == nil {
		t.Fatal("usage without a cgroup gave no error")
	}
}

// sidecarRig is a runner whose kind has the sidecar "engine": the test sidecar, on its socket.

func sidecarRig(t *testing.T) *rig {
	t.Helper()
	return newRig(t, func(c *Config) {
		k := c.Kinds["web"]
		k.SharedTmp = true
		k.Server.Env["SWITCHBOARD_ENGINE"] = "{sidecar.engine.socket}"
		k.Sidecars = map[string]runner.Sidecar{"engine": {
			Command: []string{os.Args[0]},
			Env:     map[string]string{testmcp.EnvVar: testmcp.ModeSidecar, testmcp.SocketVar: "{sidecar.engine.socket}"},
		}}
		c.Kinds["web"] = k
	})
}

func TestSidecarStartsBeforeTheServerOnTheRunnersSocket(t *testing.T) {
	t.Parallel()
	r := sidecarRig(t)

	p, err := r.start(sessionReq("web"))
	must(t, err)
	w := whoami(t, p)

	sock := filepath.Join(r.cfg.StateDir, "sock", "S1", "engine.sock")
	if w.Env["SWITCHBOARD_ENGINE"] != sock || w.Env["SWITCHBOARD_SIDECAR_ENGINE"] != sock || !exists(sock) {
		t.Fatalf("env = %v, want the socket %s", w.Env, sock)
	}
	if args := r.unitArgs("switchboard-s1.service"); !slices.Contains(args, "--property=BindPaths="+filepath.Dir(sock)+"/tmp:/tmp") {
		t.Fatalf("the server does not share the session's /tmp: %v", args)
	}
}

func TestSidecarLinesReachTheGatewaysLogStream(t *testing.T) {
	t.Parallel()
	r := sidecarRig(t)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)
	p.Stop(wait)
	must(t, r.client.End(ctx(t), EndRequest{Session: "S1", Remove: true}))
	lines, _, err := r.client.Logs(ctx(t), sessionReq("web"))
	must(t, err)

	p, err = r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	var l SidecarLine
	for l = range lines {
		break
	}
	if l.Sidecar != "engine" || !strings.HasPrefix(l.Line, "sidecar listening on ") {
		t.Fatalf("line = %+v", l)
	}
}

func TestEndWithRemoveDeletesTheSessionsFolders(t *testing.T) {
	t.Parallel()
	r := sidecarRig(t)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)
	p.Stop(wait)

	must(t, r.client.End(ctx(t), EndRequest{Session: "S1", Remove: true}))

	for _, d := range []string{filepath.Join(r.cfg.StateDir, "sessions", "S1"), filepath.Join(r.cfg.StateDir, "sock", "S1")} {
		if exists(d) {
			t.Fatalf("%s is still there", d)
		}
	}
}

func TestEndWithoutASessionIdIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	err := r.client.End(ctx(t), EndRequest{Session: "../x", Remove: true})

	if err == nil {
		t.Fatal("an end without a session id was not refused")
	}
}

func TestLogsOfAProbeAreRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	_, _, err := r.client.Logs(ctx(t), StartRequest{Kind: "web", Probe: true})

	if err == nil || !strings.Contains(err.Error(), "no log stream") {
		t.Fatalf("err = %v", err)
	}
}

func TestLostConnectionEndsTheRunnersSessionsAfterTheGrace(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *Config) { c.ReconnectGrace = conf.Duration(50 * time.Millisecond) })
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	_ = r.client.Close()

	waitFor(t, "the session's folder to go", func() bool { return !exists(filepath.Join(r.cfg.StateDir, "sessions", "S1")) })
	waitFor(t, "the server's unit to end", func() bool { return !runsServer(r.agent) })
}

func TestWrongTokenIsRefusedAndTheRunnerHearsWhy(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(c *Config) { must(t, os.WriteFile(c.TokenFile, []byte(strings.Repeat("x", 40)), 0o600)) })

	if r.client != nil {
		t.Fatal("the gateway let in a runner with a wrong token")
	}
	waitFor(t, "the runner to log the refusal", func() bool { return strings.Contains(r.logs.String(), "wrong token") })
}

func TestStartThatTheCallerCancelsIsAnError(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	c, cancel := context.WithCancel(ctx(t))
	cancel()

	_, err := r.client.Start(c, sessionReq("web"), child.Spec{})

	if err == nil {
		t.Fatal("a cancelled start gave no error")
	}
}

func TestSignalTermEndsTheServer(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	err = r.client.Signal(ctx(t), "switchboard-s1.service", "TERM")

	must(t, err)
	waitFor(t, "the unit to be released", func() bool { return !runsServer(r.agent) })
}

func TestSessionThatRunsForAnotherProjectIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)
	other := sessionReq("web")
	other.Project = "other"

	_, err = r.start(other)

	if err == nil || !strings.Contains(err.Error(), "runs already") {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionFoldersGoToTheRunnersGroup(t *testing.T) {
	t.Parallel()
	r := sidecarRig(t)
	var mu sync.Mutex
	var given []string
	r.agent.ChownGroup = func(d string) error {
		mu.Lock()
		defer mu.Unlock()
		given = append(given, d)
		return nil
	}

	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	mu.Lock()
	defer mu.Unlock()
	for _, d := range []string{
		filepath.Join(r.cfg.StateDir, "sessions", "S1", "work"), filepath.Join(r.cfg.StateDir, "sock", "S1"),
		filepath.Join(r.cfg.StateDir, "sock"),
	} {
		if !slices.Contains(given, d) {
			t.Fatalf("folders given to the group = %v, want %s", given, d)
		}
	}
	// The gateway's portal passes through sock to a sidecar's socket, but cannot list the sessions.
	fi, err := os.Stat(filepath.Join(r.cfg.StateDir, "sock"))
	must(t, err)
	if fi.Mode().Perm() != 0o710 {
		t.Fatalf("sock has mode %v, want 0710", fi.Mode().Perm())
	}
}

func TestSessionWhoseFoldersCannotGoToTheGroupDoesNotStart(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.agent.ChownGroup = func(string) error { return errors.New("no such group") }

	_, err := r.start(sessionReq("web"))

	if err == nil || !strings.Contains(err.Error(), "no such group") {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionWhoseSocketParentCannotGoToTheGroupDoesNotStart(t *testing.T) {
	t.Parallel()
	r := sidecarRig(t)
	r.agent.ChownGroup = func(d string) error {
		if filepath.Base(d) == "sock" {
			return errors.New("no such group")
		}
		return nil
	}

	_, err := r.start(sessionReq("web"))

	if err == nil || !strings.Contains(err.Error(), "no such group") {
		t.Fatalf("err = %v", err)
	}
}

func TestSidecarThatNeverOpensItsSocketFailsTheStart(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *Config) {
		k := c.Kinds["web"]
		k.Sidecars = map[string]runner.Sidecar{"engine": {
			Command: testcmd.Command(t, "wait"), Ready: "socket", StartTimeout: conf.Duration(200 * time.Millisecond),
		}}
		c.Kinds["web"] = k
	})

	_, err := r.start(sessionReq("web"))

	if err == nil || !strings.Contains(err.Error(), "engine") {
		t.Fatalf("err = %v", err)
	}
}

// withEndpoint gives the kind "web" an endpoint "cli" with a server of its own, which sets SWITCHBOARD_EXTRA.
func withEndpoint(c *Config) {
	k := c.Kinds["web"]
	server := serverKind().Server
	server.Env = map[string]string{testmcp.EnvVar: testmcp.ModeServe, "SWITCHBOARD_EXTRA": "cli"}
	k.Endpoints = map[string]Endpoint{"cli": {Server: server}}
	c.Kinds["web"] = k
}

func TestSessionOfAnEndpointRunsTheEndpointsServer(t *testing.T) {
	t.Parallel()
	r := newRig(t, withEndpoint)
	req := sessionReq("web")
	req.Endpoint = "cli"

	p, err := r.start(req)
	must(t, err)
	w := whoami(t, p)

	if w.Env["SWITCHBOARD_EXTRA"] != "cli" || w.Env["SWITCHBOARD_ENDPOINT"] != "cli" {
		t.Fatalf("env = %v", w.Env)
	}
}

func TestProbeOfAnEndpointHasAUnitOfItsOwn(t *testing.T) {
	t.Parallel()
	r := newRig(t, withEndpoint)

	p, err := r.start(StartRequest{Kind: "web", Probe: true, Endpoint: "cli", Grace: 2 * time.Second})
	must(t, err)
	w := whoami(t, p)

	if w.Env["SWITCHBOARD_EXTRA"] != "cli" || w.Env["SWITCHBOARD_PROBE"] != "1" {
		t.Fatalf("env = %v", w.Env)
	}
	if !exists(filepath.Join(r.fake, "switchboard-probe-web_cli.service.args")) {
		t.Fatal("the endpoint's probe did not run in a unit of its own")
	}
}

func TestStartOfAnEndpointThatTheRunnerDoesNotHaveIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	req := sessionReq("web")
	req.Endpoint = "cli"

	_, err := r.start(req)

	if err == nil || !strings.Contains(err.Error(), `no endpoint "cli"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionThatRunsForAnotherEndpointIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, withEndpoint)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)
	other := sessionReq("web")
	other.Endpoint = "cli"

	_, err = r.start(other)

	if err == nil || !strings.Contains(err.Error(), "runs already") {
		t.Fatalf("err = %v", err)
	}
}

func TestServerGoesOnWhenTheRunnersNextConnectionTakesItWithinTheGrace(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	srv, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)
	whoami(t, srv.Process)
	next := r.reconnect()

	must(t, srv.Reattach(ctx(t), next))

	if w := whoami(t, srv.Process); w.Inits != 2 {
		t.Fatalf("inits = %d: want the same server, initialized twice", w.Inits)
	}
}

func TestServerWhoseStreamBrokeStopsAfterTheGrace(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *Config) { c.ReconnectGrace = conf.Duration(50 * time.Millisecond) })
	srv, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)
	whoami(t, srv.Process)

	_ = r.client.Close()

	waitFor(t, "the unit to stop", func() bool { return !runsServer(r.agent) })
}

func TestAttachOfASessionWithoutAServerIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	srv, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)
	whoami(t, srv.Process)
	srv.Stop(wait)
	waitFor(t, "the unit to end", func() bool { return !runsServer(r.agent) })

	err = srv.Reattach(ctx(t), r.client)

	if err == nil || !strings.Contains(err.Error(), "no server") {
		t.Fatalf("err = %v", err)
	}
}

func TestAttachOfAServerThatAStreamHasIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	srv, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)
	whoami(t, srv.Process)

	err = srv.Reattach(ctx(t), r.client)

	if err == nil || !strings.Contains(err.Error(), "has the server already") {
		t.Fatalf("err = %v", err)
	}
}

func TestAttachOfAProbeIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	srv, err := r.client.Start(ctx(t), StartRequest{Kind: "web", Probe: true}, child.Spec{})
	must(t, err)
	defer srv.Stop(wait)

	err = srv.Reattach(ctx(t), r.client)

	if err == nil || !strings.Contains(err.Error(), "probe") {
		t.Fatalf("err = %v", err)
	}
}

func TestLostServerIsDone(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	srv, err := r.client.Start(ctx(t), sessionReq("web"), child.Spec{})
	must(t, err)
	whoami(t, srv.Process)

	srv.Lose()

	<-srv.Done()
	if _, err := srv.Call(ctx(t), "tools/list", json.RawMessage(`{}`)); err == nil {
		t.Fatal("a lost server answered")
	}
}
