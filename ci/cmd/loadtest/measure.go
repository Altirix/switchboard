package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// snapshot is what the run measures before and after the load.
type snapshot struct {
	goroutines int
	fds        int
	children   int
	heap       uint64
}

func measure() snapshot {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return snapshot{goroutines: runtime.NumGoroutine(), fds: countFDs(), children: countChildren(), heap: m.HeapAlloc}
}

// countFDs gives the open files of this process, or -1 where /proc is missing.
func countFDs() int {
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(fds)
}

// countChildren gives the live processes whose parent is this process, or -1 where /proc is missing.
func countChildren() int {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return -1
	}
	self, n := os.Getpid(), 0
	for _, p := range procs {
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", p.Name(), "stat"))
		if err != nil {
			continue
		}
		// The fields after the name, which ends with ")", are: state, parent id, and more.
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) > 1 && fields[1] == strconv.Itoa(self) && fields[0] != "Z" {
			n++
		}
	}
	return n
}

// sessionDirs counts the session folders left in the state folder.
func sessionDirs(state string) int {
	dirs, _ := filepath.Glob(filepath.Join(state, "projects", "*", "sessions", "*"))
	return len(dirs)
}

// report is the result of a run.
type report struct {
	stats         *stats
	before, after snapshot
	elapsed       time.Duration
	drained       time.Duration
	leftDirs      int
	failures      []string
}

func (r *report) fail(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

// warmUp opens, uses and deletes one session, so that the run's first measure holds the lazy start-up of the
// HTTP client, the server and the runtime.
func warmUp(ctx context.Context, t *target) error {
	a, err := t.send(ctx, http.MethodPost, "", initBody)
	if err != nil || a.status != http.StatusOK {
		return fmt.Errorf("warm-up initialize: status %d, %w", a.status, cmpErr(err, errNoSession))
	}
	if _, err := t.send(ctx, http.MethodPost, a.sid, callBody(`"warm"`, "echo")); err != nil {
		return err
	}
	_, err = t.send(ctx, http.MethodDelete, a.sid, "")
	return err
}

func run(ctx context.Context, cfg config) (*report, error) {
	state, err := os.MkdirTemp("", "loadtest-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(state) }()
	t, stop, err := start(ctx, cfg, state)
	if err != nil {
		return nil, err
	}
	defer stop()
	if err := warmUp(ctx, t); err != nil {
		return nil, err
	}
	reapCtx, stopReaper := context.WithCancel(ctx)
	defer stopReaper()
	go t.srv.RunReaper(reapCtx, time.Duration(cfg.ReapEvery))
	settle := time.Duration(cfg.Limits.Settle)
	waitUntil(ctx, settle, func() bool { return t.srv.Live(project) == 0 })
	r := &report{stats: &stats{outcomes: map[string]int{}}, before: measure()}
	begin := time.Now()
	r.drained, err = load(ctx, cfg, t, r.stats)
	r.elapsed = time.Since(begin)
	if err != nil {
		r.fail("%v", err)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// The dropped sessions end by the reaper. Then the counts must go back down.
	if !waitUntil(ctx, settle+time.Duration(cfg.ReapEvery), func() bool { return t.srv.Live(project) == 0 }) {
		r.fail("%d sessions are still live %s after the load", t.srv.Live(project), settle)
	}
	t.client.CloseIdleConnections()
	waitUntil(ctx, settle, func() bool { return len(leaks(cfg, r.before, measure())) == 0 })
	r.after = measure()
	r.leftDirs = sessionDirs(state)
	r.check(cfg)
	return r, nil
}

// leaks gives a failure for each count of now that is over its limit, against before.
func leaks(cfg config, before, now snapshot) []string {
	var out []string
	if d := now.goroutines - before.goroutines; d > cfg.Limits.Goroutines {
		out = append(out, fmt.Sprintf("%d more goroutines after the run, over the limit of %d", d, cfg.Limits.Goroutines))
	}
	if d := now.fds - before.fds; d > cfg.Limits.FDs {
		out = append(out, fmt.Sprintf("%d more open files after the run, over the limit of %d", d, cfg.Limits.FDs))
	}
	if now.children > 0 {
		out = append(out, fmt.Sprintf("%d server processes are still running", now.children))
	}
	return out
}

func (r *report) check(cfg config) {
	s := r.stats
	if n := s.outcomes[outUnexpected]; n > 0 {
		r.fail("%d unexpected replies, for example: %s", n, strings.Join(s.examples, "; "))
	}
	if len(s.latencies) == 0 {
		r.fail("no echo call got a reply")
	} else if p := percentile(s.latencies, 0.99); p > time.Duration(cfg.Limits.P99) {
		r.fail("p99 of the echo calls is %s, over the limit of %s", p, time.Duration(cfg.Limits.P99))
	}
	r.failures = append(r.failures, leaks(cfg, r.before, r.after)...)
	if d := mib(r.after.heap) - mib(r.before.heap); d > cfg.Limits.HeapMiB {
		r.fail("the heap grew by %.1f MiB, over the limit of %g MiB", d, cfg.Limits.HeapMiB)
	}
	if r.leftDirs > 0 {
		r.fail("%d session folders are left in the state folder", r.leftDirs)
	}
}

func mib(b uint64) float64 { return float64(b) / (1 << 20) }

// percentile gives the value at q, from 0 to 1, of the latencies.
func percentile(d []time.Duration, q float64) time.Duration {
	s := slices.Sorted(slices.Values(d))
	return s[int(q*float64(len(s)-1))]
}

func (r *report) markdown(cfg config) string {
	var b strings.Builder
	s := r.stats
	result := "passed"
	if len(r.failures) > 0 {
		result = "FAILED"
	}
	fmt.Fprintf(&b, "# Load run: %s\n\n", result)
	fmt.Fprintf(&b, "%d workers for %s on a cap of %s. %d sessions opened.",
		cfg.Workers, r.elapsed.Round(time.Second), capOf(cfg), s.opened.Load())
	if r.drained > 0 {
		fmt.Fprintf(&b, " The drain took %s.", r.drained.Round(time.Millisecond))
	}
	b.WriteString("\n\n| Outcome | Count |\n|---|---:|\n")
	for _, k := range slices.Sorted(maps.Keys(s.outcomes)) {
		fmt.Fprintf(&b, "| %s | %d |\n", k, s.outcomes[k])
	}
	if len(s.latencies) > 0 {
		b.WriteString("\n| Echo latency | p50 | p90 | p99 | max |\n|---|---:|---:|---:|---:|\n|  ")
		for _, q := range []float64{0.5, 0.9, 0.99, 1} {
			fmt.Fprintf(&b, "| %s ", percentile(s.latencies, q).Round(10*time.Microsecond))
		}
		b.WriteString("|\n")
	}
	b.WriteString("\n| Measure | Before | After |\n|---|---:|---:|\n")
	fmt.Fprintf(&b, "| goroutines | %d | %d |\n| open files | %d | %d |\n| server processes | %d | %d |\n",
		r.before.goroutines, r.after.goroutines, r.before.fds, r.after.fds, r.before.children, r.after.children)
	fmt.Fprintf(&b, "| heap MiB | %.1f | %.1f |\n| session folders | | %d |\n", mib(r.before.heap), mib(r.after.heap), r.leftDirs)
	if len(r.failures) > 0 {
		b.WriteString("\n## Failures\n\n")
		for _, f := range r.failures {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	}
	return b.String()
}

// capOf gives the kind's maxSessions as the config writes it.
func capOf(cfg config) string {
	var k struct {
		MaxSessions int `json:"maxSessions"`
	}
	if err := json.Unmarshal(cfg.Kind, &k); err != nil || k.MaxSessions == 0 {
		return "the default"
	}
	return strconv.Itoa(k.MaxSessions)
}
