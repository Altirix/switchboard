// Command badges writes the README badges: one shields.io endpoint JSON file a badge, named <badge>.json, from the
// reports of a CI or release run. .github/workflows/badges.yml publishes them on the badges branch
// (docs/developer-guide.md, section 10). Labels and colours are in ci/badges.json.
//
//	badges [-config ci/badges.json] [-gomod go.mod] <out dir> [-coverage coverage/cover.out] [-mutation coverage/mutation.json]
//
// An input that is missing is skipped with a warning, so the other badges still update.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/ci/coverage"
)

// style is a badge's label and its colour steps, highest first.
type style struct {
	Label  string `json:"label"`
	Colors []step `json:"colors"`
}

// step is [lowest percent, shields.io colour] in the config.
type step struct {
	Lowest float64
	Color  string
}

func (s *step) UnmarshalJSON(b []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(b, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("a colour step is [lowest percent, colour], not %s", b)
	}
	if err := json.Unmarshal(pair[0], &s.Lowest); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &s.Color)
}

type config struct {
	Branch string           `json:"branch"`
	Badges map[string]style `json:"badges"`
}

// endpoint is a shields.io endpoint file: https://shields.io/badges/endpoint-badge.
type endpoint struct {
	SchemaVersion int    `json:"schemaVersion"`
	Label         string `json:"label"`
	Message       string `json:"message"`
	Color         string `json:"color"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "badges:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("badges", flag.ContinueOnError)
	f.SetOutput(stderr)
	configPath := f.String("config", "ci/badges.json", "labels and colours")
	gomod := f.String("gomod", "go.mod", "go.mod of the module, for the cover profile")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() == 0 {
		return errors.New("usage: badges [-config FILE] [-gomod FILE] <out dir> [-coverage FILE] [-mutation FILE]")
	}
	out := f.Arg(0)
	inputs := flag.NewFlagSet("inputs", flag.ContinueOnError)
	inputs.SetOutput(stderr)
	coveragePath := inputs.String("coverage", "", "cover profile of the tests")
	mutationPath := inputs.String("mutation", "", "gremlins JSON report")
	if err := inputs.Parse(f.Args()[1:]); err != nil {
		return err
	}
	var cfg config
	if err := readJSON(*configPath, &cfg); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o750); err != nil {
		return err
	}
	readers := []struct {
		name, path string
		percent    func(string) (float64, error)
	}{
		{"coverage", *coveragePath, func(p string) (float64, error) { return coveragePercent(p, *gomod) }},
		{"mutation", *mutationPath, mutationPercent},
	}
	for _, r := range readers {
		if r.path == "" {
			continue
		}
		percent, err := r.percent(r.path)
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "badges: skipping %s, %s is missing\n", r.name, r.path)
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", r.name, err)
		}
		if err := write(out, r.name, cfg, percent, stdout); err != nil {
			return err
		}
	}
	return nil
}

func write(out, name string, cfg config, percent float64, stdout io.Writer) error {
	s, ok := cfg.Badges[name]
	if !ok {
		return fmt.Errorf("the config has no badge %s", name)
	}
	e := endpoint{SchemaVersion: 1, Label: s.Label, Message: fmt.Sprintf("%.1f%%", percent), Color: s.color(percent)}
	b, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	//nolint:gosec // The badge is public, and the folder is the one the caller names.
	if err := os.WriteFile(filepath.Join(out, name+".json"), append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: %s (%s)\n", name, e.Message, e.Color)
	return nil
}

// color gives the colour of the first step whose lowest percent the value reaches, or lightgrey.
func (s style) color(percent float64) string {
	for _, st := range s.Colors {
		if percent >= st.Lowest {
			return st.Color
		}
	}
	return "lightgrey"
}

func coveragePercent(profilePath, gomod string) (float64, error) {
	mod, err := os.ReadFile(gomod) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return 0, err
	}
	module := ""
	for line := range strings.SplitSeq(string(mod), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			module = strings.TrimSpace(m)
		}
	}
	f, err := os.Open(profilePath) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	p, err := coverage.Parse(f, module)
	if err != nil {
		return 0, err
	}
	return p.Total().Percent(), nil
}

func mutationPercent(path string) (float64, error) {
	var report struct {
		TestEfficacy *float64 `json:"test_efficacy"`
	}
	if err := readJSON(path, &report); err != nil {
		return 0, err
	}
	if report.TestEfficacy == nil {
		return 0, errors.New("the report has no test_efficacy")
	}
	return *report.TestEfficacy, nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
