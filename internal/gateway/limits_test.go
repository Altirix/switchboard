package gateway

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
)

// withCaps gives the config a runner of the gateway's host, which has not connected. cappedServer makes a gateway
// that knows the runner's caps as if it had.
func withCaps(t *testing.T, cfg *Config) {
	t.Helper()
	dir := shortDir(t)
	tokenFile := filepath.Join(dir, "token")
	writeFile(t, tokenFile, runnerToken)
	cfg.Runner = &RunnerClient{Socket: filepath.Join(dir, "r.sock"), TokenFile: tokenFile}
}

// cappedServer makes a gateway of cfg, whose runner of its host says that the kind "p" has the cap.
func cappedServer(t *testing.T, cfg Config, capLimits runner.Limits) *Server {
	t.Helper()
	withCaps(t, &cfg)
	s := mustNew(t, cfg, Options{})
	s.runners.state[LocalRunner].hello = remote.Hello{Kinds: map[string]remote.Offer{"p": {Cap: capLimits}}}
	return s
}

func TestOwnerLimitsReachTheSessionsUnitButNotTheProbes(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, _ *Options) {
		c.StateDir = shortDir(t)
		fake = withRunnerKind(t, c, remote.Kind{User: "switchboard-server", MemoryMax: "1G", TasksMax: "64"})
	})
	if _, err := e.srv.SetKindLimits(t.Context(), "p", runner.Limits{TasksMax: 8}); err != nil {
		t.Fatal(err)
	}

	sid := e.open()
	e.tool(sid, "whoami")

	session := readFile(t, filepath.Join(fake, runner.SessionUnit(sid)+".args"))
	for _, want := range []string{"--property=TasksMax=8", "--property=MemoryMax=1073741824"} {
		if !strings.Contains(session, want) {
			t.Errorf("the session's unit has no %s: %s", want, session)
		}
	}
	if probe := readFile(t, filepath.Join(fake, "switchboard-probe-p.service.args")); !strings.Contains(probe, "--property=TasksMax=64") {
		t.Errorf("the probe's unit does not get the cap: %s", probe)
	}
}

func TestKindLimitsSurviveARestart(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t)
	first := cappedServer(t, cfg, runner.Limits{MemoryMax: 2 << 30})
	if _, err := first.SetKindLimits(t.Context(), "p", runner.Limits{MemoryMax: 512 << 20}); err != nil {
		t.Fatal(err)
	}
	first.Shutdown()

	second := cappedServer(t, cfg, runner.Limits{MemoryMax: 2 << 30})
	t.Cleanup(second.Shutdown)

	got, ok := second.KindLimits("p")
	if want := (KindLimits{Cap: runner.Limits{MemoryMax: 2 << 30}, Set: runner.Limits{MemoryMax: 512 << 20}}); !ok || got != want {
		t.Fatalf("after a restart = %+v, %v; want %+v", got, ok, want)
	}
	if kinds := second.Kinds(); kinds[0].Limits == nil || kinds[0].Limits.Applied().String() != "memory 512M" {
		t.Errorf("Kinds does not show the limits: %+v", kinds[0].Limits)
	}
}

func TestClearedLimitsTakeTheCap(t *testing.T) {
	t.Parallel()
	s := cappedServer(t, testConfig(t), runner.Limits{TasksMax: 64})
	t.Cleanup(s.Shutdown)
	if _, err := s.SetKindLimits(t.Context(), "p", runner.Limits{TasksMax: 8}); err != nil {
		t.Fatal(err)
	}

	cleared, err := s.SetKindLimits(t.Context(), "p", runner.Limits{})

	if err != nil || cleared.Applied() != (runner.Limits{TasksMax: 64}) {
		t.Fatalf("cleared = %+v, %v", cleared, err)
	}
	if _, found, err := kindLimits.Read(t.Context(), s.State(), "p"); found || err != nil {
		t.Errorf("the store keeps the cleared kind: %v, %v", found, err)
	}
}

func TestKindLimitsAreRefused(t *testing.T) {
	t.Parallel()
	s := cappedServer(t, testConfig(t), runner.Limits{MemoryMax: 1 << 30, TasksMax: 64})
	t.Cleanup(s.Shutdown)
	bare := mustNew(t, testConfig(t), Options{})
	t.Cleanup(bare.Shutdown)

	for name, c := range map[string]struct {
		srv  *Server
		kind string
		l    runner.Limits
		want func(error) bool
	}{
		"no such kind":     {s, "nope", runner.Limits{}, func(err error) bool { return errors.Is(err, ErrNoKind) }},
		"no runner":        {bare, "p", runner.Limits{TasksMax: 1}, func(err error) bool { return errors.Is(err, ErrNoRunner) }},
		"above the memory": {s, "p", runner.Limits{MemoryMax: 2 << 30}, func(err error) bool { return err != nil && strings.Contains(err.Error(), "memoryMax") }},
		"above the tasks":  {s, "p", runner.Limits{TasksMax: 65}, func(err error) bool { return err != nil && strings.Contains(err.Error(), "tasksMax") }},
	} {
		if _, err := c.srv.SetKindLimits(t.Context(), c.kind, c.l); !c.want(err) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, ok := bare.KindLimits("p"); ok {
		t.Error("a gateway without the runner gives limits")
	}
	if all, err := kindLimits.ReadAll(t.Context(), s.State(), ""); len(all) != 0 || err != nil {
		t.Errorf("a refused change wrote %v, %v", all, err)
	}
}

func TestALoweredCapWinsOverTheOwnersLimits(t *testing.T) {
	t.Parallel()
	k := KindLimits{Cap: runner.Limits{MemoryMax: 1 << 30, TasksMax: 64}, Set: runner.Limits{MemoryMax: 2 << 30, TasksMax: 8}}
	if got := k.Applied(); got != (runner.Limits{MemoryMax: 1 << 30, TasksMax: 8}) {
		t.Errorf("Applied = %+v", got)
	}
}

func TestABadLimitsFileStopsTheStart(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		"{":                        "limits",
		`{"version":2,"kinds":{}}`: "version 2",
	} {
		cfg := testConfig(t)
		writeFile(t, filepath.Join(cfg.StateDir, "limits.json"), body)
		if _, err := New(cfg, Options{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", body, err)
		}
	}
}
