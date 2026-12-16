// Command loadtest puts load on a gateway for a time, then checks that it cleaned up after itself
// (docs/developer-guide.md, section 12). The gateway runs in this process, and the fake MCP server of the tests
// (internal/testmcp) is this same binary, started as a child. The settings are in ci/load.json.
//
//	loadtest [-config ci/load.json] [-duration 10m] [-report FILE]
//
// Workers open sessions, send calls, cancel slow calls, and delete or drop their sessions. The gateway refuses and
// evicts sessions at its cap, and drains once. At the end every session must have ended, and the goroutines, open
// files, child processes and heap must be back near their counts from before the run. It prints a Markdown report
// and exits 1 when a limit fails.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/testmcp"
)

type config struct {
	Duration        gateway.Duration `json:"duration"`
	Workers         int              `json:"workers"`
	CallsPerSession int              `json:"callsPerSession"`
	SlowShare       float64          `json:"slowShare"`
	SlowCancel      gateway.Duration `json:"slowCancel"`
	Endings         struct {
		Delete float64 `json:"delete"`
		Drop   float64 `json:"drop"`
	} `json:"endings"`
	ReapEvery gateway.Duration `json:"reapEvery"`
	Drain     bool             `json:"drain"`
	Kind      json.RawMessage  `json:"kind"`
	Limits    limits           `json:"limits"`
}

type limits struct {
	P99        gateway.Duration `json:"p99"`
	Goroutines int              `json:"goroutines"`
	FDs        int              `json:"fds"`
	HeapMiB    float64          `json:"heapMiB"`
	Settle     gateway.Duration `json:"settle"`
}

// errFailed is the error of a run that broke a limit.
var errFailed = errors.New("the load run broke a limit")

func main() {
	testmcp.MainIfChild()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := cli(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		os.Exit(1)
	}
}

func cli(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("loadtest", flag.ContinueOnError)
	f.SetOutput(stderr)
	configPath := f.String("config", "ci/load.json", "the settings")
	duration := f.Duration("duration", 0, "how long the workers run, in place of the config's duration")
	reportPath := f.String("report", "", "also write the report to this file")
	if err := f.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	if *duration > 0 {
		cfg.Duration = gateway.Duration(*duration)
	}
	r, err := run(ctx, cfg)
	if err != nil {
		return err
	}
	text := r.markdown(cfg)
	fmt.Fprint(stdout, text)
	if *reportPath != "" {
		if err := os.WriteFile(*reportPath, []byte(text), 0o644); err != nil { //nolint:gosec // The report is for people.
			return err
		}
	}
	if len(r.failures) > 0 {
		return fmt.Errorf("%w: %d checks", errFailed, len(r.failures))
	}
	return nil
}

func loadConfig(path string) (config, error) {
	var c config
	b, err := os.ReadFile(path) //nolint:gosec // The path is a command-line argument of a CI tool.
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	switch {
	case c.Duration <= 0 || c.Workers <= 0 || c.CallsPerSession <= 0:
		return c, fmt.Errorf("%s: duration, workers and callsPerSession must be above zero", path)
	case c.ReapEvery <= 0 || c.Limits.P99 <= 0 || c.Limits.Settle <= 0:
		return c, fmt.Errorf("%s: reapEvery, limits.p99 and limits.settle must be above zero", path)
	case len(c.Kind) == 0:
		return c, fmt.Errorf("%s: no kind", path)
	}
	return c, nil
}

// waitUntil checks cond until it is true or d has gone. It reports the last result.
func waitUntil(ctx context.Context, d time.Duration, cond func() bool) bool {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-ctx.Done():
			return cond()
		case <-tick.C:
		}
	}
	return true
}
