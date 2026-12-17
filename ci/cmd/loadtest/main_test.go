package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools)
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

const shortRun = `{"duration":"3s","workers":6,"callsPerSession":10,"slowShare":0.1,"slowCancel":"30ms",
	"endings":{"delete":0.5,"drop":0.5},"reapEvery":"100ms","drain":true,
	"kind":{"maxSessions":2,"idleTimeout":"500ms","evictAfterIdle":"100ms","stopGrace":"2s"},
	"limits":{"p99":"5s","goroutines":10,"fds":10,"heapMiB":64,"settle":"20s"}}`

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "load.json")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestAShortRun counts the goroutines, open files and child processes of the whole process, so it does not run
// beside the other tests. Go runs it before them.
func TestAShortRun(t *testing.T) { //nolint:paralleltest // See above.
	report := filepath.Join(t.TempDir(), "load.md")
	var out, errs bytes.Buffer
	if err := cli(t.Context(), []string{"-config", write(t, shortRun), "-duration", "2s", "-report", report}, &out, &errs); err != nil {
		t.Fatalf("%v\n%s%s", err, out.String(), errs.String())
	}
	for _, want := range []string{"# Load run: passed", "6 workers for 2s on a cap of 2", "| ok |", "| refused at the cap or in the drain |", "The drain took"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not hold %q:\n%s", want, out.String())
		}
	}
	b, err := os.ReadFile(report) //nolint:gosec // The test made the path.
	if err != nil || string(b) != out.String() {
		t.Errorf("report file: %v", err)
	}
}

func TestConfigErrors(t *testing.T) {
	t.Parallel()
	tests := map[string][]string{
		"not json":       {"-config", write(t, "{")},
		"no workers":     {"-config", write(t, strings.Replace(shortRun, `"workers":6`, `"workers":0`, 1))},
		"no reaper":      {"-config", write(t, strings.Replace(shortRun, `"reapEvery":"100ms"`, `"reapEvery":"0s"`, 1))},
		"no kind":        {"-config", write(t, strings.Replace(shortRun, `"kind":{`, `"other":{`, 1))},
		"a bad kind":     {"-config", write(t, strings.Replace(shortRun, `"maxSessions":2`, `"maxSessions":"x"`, 1))},
		"bad command":    {"-x"},
		"missing config": {"-config", filepath.Join(t.TempDir(), "none.json")},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			if err := cli(t.Context(), args, &out, &out); err == nil || errors.Is(err, errFailed) {
				t.Errorf("err = %v, want a config error", err)
			}
		})
	}
}

func TestStoppedRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := cli(ctx, []string{"-config", write(t, shortRun)}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Error("a run that is stopped before it starts must fail")
	}
}

func TestChecks(t *testing.T) {
	t.Parallel()
	cfg, err := loadConfig(write(t, shortRun))
	if err != nil {
		t.Fatal(err)
	}
	r := &report{
		stats:    &stats{outcomes: map[string]int{outUnexpected: 2}, examples: []string{"echo: status 500"}},
		before:   snapshot{goroutines: 5, fds: 10, heap: 1 << 20},
		after:    snapshot{goroutines: 50, fds: 30, children: 1, heap: 100 << 20},
		leftDirs: 3,
	}
	r.check(cfg)
	got := strings.Join(r.failures, "\n")
	for _, want := range []string{
		"2 unexpected replies", "echo: status 500", "no echo call", "45 more goroutines",
		"20 more open files", "1 server processes", "grew by 99.0 MiB", "3 session folders",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the failures do not hold %q:\n%s", want, got)
		}
	}
	if md := r.markdown(cfg); !strings.Contains(md, "# Load run: FAILED") || !strings.Contains(md, "## Failures") {
		t.Errorf("report:\n%s", md)
	}
	r = &report{stats: &stats{outcomes: map[string]int{}, latencies: []time.Duration{time.Minute}}}
	r.check(cfg)
	if len(r.failures) != 1 || !strings.Contains(r.failures[0], "p99 of the echo calls is 1m0s") {
		t.Errorf("failures = %q", r.failures)
	}
}

func TestPercentile(t *testing.T) {
	t.Parallel()
	d := []time.Duration{5, 1, 4, 2, 3}
	if percentile(d, 0.5) != 3 || percentile(d, 1) != 5 || percentile(d, 0) != 1 {
		t.Error("percentile")
	}
}

func TestCapOf(t *testing.T) {
	t.Parallel()
	if got := capOf(config{Kind: []byte(`{}`)}); got != "the default" {
		t.Errorf("capOf = %q", got)
	}
}

// countChildren counts every child of the process. A parallel test could end a child of its own between the two
// counts, so this test runs alone.
//
//nolint:paralleltest // See above.
func TestCountChildren(t *testing.T) {
	before := countChildren()
	argv := testcmd.Command(t, "wait")
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...) //nolint:gosec // G204: the test binary.
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if got := countChildren(); got < before+1 {
		t.Errorf("children = %d, want at least %d", got, before+1)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if countFDs() <= 0 {
		t.Error("no open files counted")
	}
}
