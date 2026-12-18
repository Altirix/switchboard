package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// readyz asks the gateway's readiness probe, with the query when it is not empty.
func readyz(t *testing.T, e *env, query string) (int, Readiness, string) {
	t.Helper()
	url := e.http.URL + ReadyPath
	if query != "" {
		url += "?" + query
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	must(t, err)
	resp, err := e.http.Client().Do(req)
	must(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	must(t, err)
	var rd Readiness
	if err := json.Unmarshal(b, &rd); err != nil {
		t.Fatalf("the probe's body is not JSON: %s", b)
	}
	return resp.StatusCode, rd, string(b)
}

// checkOf gives the check or warning of the name, and fails the test when the result has none.
func checkOf(t *testing.T, rd Readiness, name string) Check {
	t.Helper()
	all := slices.Concat(rd.Checks, rd.Warnings)
	i := slices.IndexFunc(all, func(c Check) bool { return c.Name == name })
	if i < 0 {
		t.Fatalf("no check %q in %+v", name, rd)
	}
	return all[i]
}

func checkNames(rd Readiness) []string {
	var names []string
	for _, c := range slices.Concat(rd.Checks, rd.Warnings) {
		names = append(names, c.Name)
	}
	return names
}

func TestReadyzPassesOnAHealthyGateway(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusOK || !rd.Ready || len(rd.Failed()) != 0 {
		t.Fatalf("status %d, %+v", status, rd)
	}
	for _, name := range []string{CheckState, CheckSpace, CheckDrain} {
		checkOf(t, rd, name)
	}
}

func TestReadyzLeavesOutTheChecksThatTheConfigDoesNotNeed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })

	_, rd, _ := readyz(t, e, "")

	names := checkNames(rd)
	if slices.Contains(names, CheckRunner) || slices.Contains(names, CheckRelay) || slices.Contains(names, CheckRunners) {
		t.Fatalf("a gateway without runners and relay has checks %v", names)
	}
}

func TestReadyzFailsWhileTheHostDrains(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })
	must(t, e.srv.Drain(""))

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusServiceUnavailable || rd.Ready || !slices.Equal(rd.Failed(), []string{CheckDrain}) {
		t.Fatalf("status %d, %+v", status, rd)
	}
}

func TestReadyzPassesAgainAfterAResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })
	must(t, e.srv.Drain(""))
	readyz(t, e, "")
	e.srv.Resume("")

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusOK || !rd.Ready {
		t.Fatalf("status %d, %+v", status, rd)
	}
}

func TestReadyzIgnoresTheDrainOfOneProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })
	must(t, e.srv.Drain("p"))

	status, _, _ := readyz(t, e, "")

	if status != http.StatusOK {
		t.Fatalf("a project's drain made the host not ready: %d", status)
	}
}

func TestReadyzFailsWhenTheStateFolderIsGone(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })
	must(t, os.RemoveAll(e.cfg.StateDir))

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusServiceUnavailable || checkOf(t, rd, CheckState).OK || checkOf(t, rd, CheckSpace).OK {
		t.Fatalf("status %d, %+v", status, rd)
	}
}

func TestReadyzFailsBelowTheFreeSpace(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = math.MaxInt64 })

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusServiceUnavailable || !slices.Equal(rd.Failed(), []string{CheckSpace}) {
		t.Fatalf("status %d, %+v", status, rd)
	}
}

func TestReadyzKeepsTheSlowResultsForAFewSeconds(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })
	readyz(t, e, "")
	must(t, os.RemoveAll(e.cfg.StateDir))

	cached, _, _ := readyz(t, e, "")
	e.clock.Add(readyCache)
	fresh, _, _ := readyz(t, e, "")

	if cached != http.StatusOK || fresh != http.StatusServiceUnavailable {
		t.Fatalf("within the cache time %d, after it %d", cached, fresh)
	}
}

func TestReadyzGivesReasonsOnlyWhenVerbose(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = math.MaxInt64 })

	_, brief, _ := readyz(t, e, "")
	_, verbose, body := readyz(t, e, "verbose")

	if checkOf(t, brief, CheckSpace).Reason != "" {
		t.Errorf("the brief answer has a reason: %+v", brief)
	}
	if checkOf(t, verbose, CheckSpace).Reason == "" {
		t.Errorf("the verbose answer has no reason: %+v", verbose)
	}
	if strings.Contains(body, e.cfg.StateDir) {
		t.Errorf("the verbose answer names the state folder: %s", body)
	}
}

func TestReadyzAnswersOnlyGetAndHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { c.MinFreeSpace = 1 << 20 })
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.http.URL+ReadyPath, nil)
	must(t, err)

	resp, err := e.http.Client().Do(req)

	must(t, err)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST gave %d", resp.StatusCode)
	}
}

func TestReadyzPassesWhenTheRunnerAnswers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.StateDir, c.MinFreeSpace = shortDir(t), 1<<20
		withRunner(t, c)
	})

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusOK || !checkOf(t, rd, CheckRunner).OK {
		t.Fatalf("status %d, %+v", status, rd)
	}
}

func TestReadyzFailsWhenTheRunnerIsGone(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.StateDir, c.MinFreeSpace = shortDir(t), 1<<20
		withRunner(t, c)
	})
	must(t, os.Remove(e.cfg.Runner.Socket))

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusServiceUnavailable || !slices.Equal(rd.Failed(), []string{CheckRunner}) {
		t.Fatalf("status %d, %+v", status, rd)
	}
}

func TestReadyzDoesNotWaitForARunnerThatHangs(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		c.StateDir, c.MinFreeSpace = shortDir(t), 1<<20
		o.ReadyTimeout = 50 * time.Millisecond
		withRunner(t, c)
	})
	// A socket that takes each connection and never answers.
	must(t, os.Remove(e.cfg.Runner.Socket))
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", e.cfg.Runner.Socket)
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })

	status, rd, _ := readyz(t, e, "")

	// The other checks get the same short time; under load they can run out of it too, so only the runner's
	// result is asserted. Other tests cover them.
	if status != http.StatusServiceUnavailable || !slices.Contains(rd.Failed(), CheckRunner) {
		t.Fatalf("status %d, %+v", status, rd)
	}
}

func TestReadyzWarnsUntilTheRelayCalls(t *testing.T) {
	t.Parallel()
	e, _ := relayEnv(t)

	_, rd, _ := readyz(t, e, "")

	if !slices.Equal(rd.Warned(), []string{CheckRelay}) || slices.Contains(rd.Failed(), CheckRelay) {
		t.Fatalf("%+v", rd)
	}
}

func TestReadyzStaysReadyWithoutTheRelay(t *testing.T) {
	t.Parallel()
	e, _ := relayEnv(t)

	status, rd, _ := readyz(t, e, "")

	if status != http.StatusOK || !rd.Ready {
		t.Fatalf("a relay that has not called made the host not ready: status %d, %+v", status, rd)
	}
}

func TestReadyzPassesTheRelayCheckAfterACall(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	relayDo(t, ts, http.MethodGet, "/v1/projects", "", testSecret)

	_, rd, _ := readyz(t, e, "")

	if !checkOf(t, rd, CheckRelay).OK {
		t.Fatalf("%+v", rd)
	}
}

func TestReadyzDoesNotCountACallWithoutTheSecret(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	relayDo(t, ts, http.MethodGet, "/v1/projects", "", "wrong")

	_, rd, _ := readyz(t, e, "")

	if checkOf(t, rd, CheckRelay).OK {
		t.Fatalf("a call without the secret passed the relay check: %+v", rd)
	}
}

func TestReadyzFailsWhenTheRelayStaysAway(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	relayDo(t, ts, http.MethodGet, "/v1/projects", "", testSecret)
	e.clock.Add(RelayStale + time.Second)

	_, rd, _ := readyz(t, e, "")

	if checkOf(t, rd, CheckRelay).OK {
		t.Fatalf("%+v", rd)
	}
}

func TestReadyzAnswersAsSoonAsEachCheckAnswers(t *testing.T) {
	t.Parallel()
	// The time limit is far above the test's own timeout, so a probe that waits for it never answers.
	e := newEnv(t, func(c *Config, o *Options) {
		c.StateDir, c.MinFreeSpace = shortDir(t), 1<<20
		o.ReadyTimeout = 24 * time.Hour
		withRunner(t, c)
	})

	status, _, _ := readyz(t, e, "")

	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
}

func TestReadyzPassesTheRelayCheckUpToRelayStaleAfterACall(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	relayDo(t, ts, http.MethodGet, "/v1/projects", "", testSecret)
	e.clock.Add(RelayStale)

	_, rd, _ := readyz(t, e, "")

	if !checkOf(t, rd, CheckRelay).OK {
		t.Fatalf("%+v", rd)
	}
}

// syncBuffer is a log that tests read while the gateway writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestReadyzLogsAFailureOnceAndTheRecovery(t *testing.T) {
	t.Parallel()
	var log syncBuffer
	e := newEnv(t, func(c *Config, o *Options) {
		c.MinFreeSpace = 1 << 20
		o.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	state := e.cfg.StateDir
	must(t, os.Rename(state, state+".away"))
	readyz(t, e, "")
	e.clock.Add(readyCache)
	readyz(t, e, "")
	must(t, os.Rename(state+".away", state))
	e.clock.Add(readyCache)

	readyz(t, e, "")

	text := log.String()
	if n := strings.Count(text, `msg="not ready" check=state`); n != 1 {
		t.Errorf("the failure of the state check is logged %d times:\n%s", n, text)
	}
	if !strings.Contains(text, `msg="ready again" check=state`) {
		t.Errorf("the recovery is not logged:\n%s", text)
	}
}

// Many gateways at once keep the scheduler busy, as on a loaded host, so a check's goroutine can stop between its
// result and its end.
func TestReadyzPassesOnProbesThatFollowEachOtherAtOnce(t *testing.T) {
	t.Parallel()
	for g := range 16 {
		t.Run(fmt.Sprint("gateway ", g), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			var failed []string

			for range 100 {
				e.clock.Add(readyCache)
				if code, rd, body := readyz(t, e, "verbose"); code != http.StatusOK || !rd.Ready {
					failed = append(failed, body)
				}
			}

			if len(failed) > 0 {
				t.Errorf("%d of 100 probes right after the cache ran out failed, the first:\n%s", len(failed), failed[0])
			}
		})
	}
}
