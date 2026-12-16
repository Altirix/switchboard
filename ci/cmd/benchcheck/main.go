// Command benchcheck compares two outputs of go test -bench and fails when a benchmark got slower or uses more
// memory than ci/bench.json allows (docs/developer-guide.md, section 12). It compares the median of each unit.
//
//	benchcheck [-config ci/bench.json] <base output> <new output>
//
// It prints a Markdown table. A benchmark that only one side has is listed and does not fail.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type config struct {
	Limits map[string]float64 `json:"limits"`
	Slack  map[string]float64 `json:"slack"`
}

// results holds the values of each benchmark, by name and then by unit.
type results map[string]map[string][]float64

// errSlower is the error of a run that found a regression.
var errSlower = errors.New("a benchmark is over its limit")

func main() {
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "benchcheck:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("benchcheck", flag.ContinueOnError)
	f.SetOutput(stderr)
	configPath := f.String("config", "ci/bench.json", "the limits")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 2 {
		return errors.New("give the base output and the new output")
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	base, err := parseFile(f.Arg(0))
	if err != nil {
		return err
	}
	head, err := parseFile(f.Arg(1))
	if err != nil {
		return err
	}
	return compare(cfg, base, head, stdout)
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
	if len(c.Limits) == 0 {
		return c, fmt.Errorf("%s: no limits", path)
	}
	return c, nil
}

func parseFile(path string) (results, error) {
	file, err := os.Open(path) //nolint:gosec // The path is a command-line argument of a CI tool.
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return parse(file)
}

// procs is the -GOMAXPROCS suffix that go test adds to a benchmark name.
var procs = regexp.MustCompile(`-\d+$`)

// parse reads the result lines of go test -bench: a name, the iterations, then pairs of a value and a unit.
func parse(r io.Reader) (results, error) {
	out := results{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 || !strings.HasPrefix(fields[0], "Benchmark") || len(fields)%2 != 0 {
			continue
		}
		if _, err := strconv.Atoi(fields[1]); err != nil {
			continue
		}
		name := procs.ReplaceAllString(fields[0], "")
		if out[name] == nil {
			out[name] = map[string][]float64{}
		}
		for i := 2; i+1 < len(fields); i += 2 {
			v, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", fields[0], err)
			}
			out[name][fields[i+1]] = append(out[name][fields[i+1]], v)
		}
	}
	return out, sc.Err()
}

func median(v []float64) float64 {
	s := slices.Sorted(slices.Values(v))
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// verdict says whether a change from base to head is within the unit's limit, and the change in percent.
func (c config) verdict(unit string, base, head float64) (bool, float64) {
	pct := 0.0
	if base > 0 {
		pct = (head - base) / base * 100
	}
	if head-base <= c.Slack[unit] {
		return true, pct
	}
	return base > 0 && pct <= c.Limits[unit], pct
}

func compare(cfg config, base, head results, w io.Writer) error {
	units := slices.Sorted(maps.Keys(cfg.Limits))
	fmt.Fprintln(w, "| Benchmark | Unit | Base | New | Change | Result |")
	fmt.Fprintln(w, "|---|---|---:|---:|---:|---|")
	failed := 0
	for _, name := range slices.Sorted(maps.Keys(head)) {
		old, ok := base[name]
		if !ok {
			fmt.Fprintf(w, "| %s | | | | | new |\n", name)
			continue
		}
		for _, unit := range units {
			if len(old[unit]) == 0 || len(head[name][unit]) == 0 {
				continue
			}
			o, n := median(old[unit]), median(head[name][unit])
			ok, pct := cfg.verdict(unit, o, n)
			result := "ok"
			if !ok {
				result = fmt.Sprintf("**over the limit of +%g%%**", cfg.Limits[unit])
				failed++
			}
			fmt.Fprintf(w, "| %s | %s | %.6g | %.6g | %+.1f%% | %s |\n", name, unit, o, n, pct, result)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(base)) {
		if _, ok := head[name]; !ok {
			fmt.Fprintf(w, "| %s | | | | | gone |\n", name)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%w: %d values", errSlower, failed)
	}
	return nil
}
