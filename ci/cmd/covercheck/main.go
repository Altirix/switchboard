// Command covercheck applies the coverage rules of ci/coverage.json to a cover profile.
//
//	covercheck floor -profile coverage/cover.out
//	covercheck diff -profile coverage/cover.out -base origin/main
//
// It writes a Markdown report to stdout, for the CI step summary, and exits 1 when a rule fails.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/ci/cliutil"
	"github.com/Altirix/switchboard/ci/coverage"
)

type config struct {
	FloorPercent           float64  `json:"floorPercent"`
	ChangedLinesMinPercent float64  `json:"changedLinesMinPercent"`
	MaxListedRanges        int      `json:"maxListedRanges"`
	ChildOnlyFiles         []string `json:"childOnlyFiles"`
}

// errFailed means a rule failed. The report already says which.
var errFailed = errors.New("coverage rule failed")

func main() {
	cliutil.Exit("covercheck", run(os.Args[1:], os.Stdout, gitDiff), errFailed)
}

func gitDiff(base string) (io.Reader, error) {
	if strings.HasPrefix(base, "-") {
		return nil, fmt.Errorf("base %q looks like an option, not a git ref", base)
	}
	//nolint:gosec // base is a git ref from the developer or CI, passed as one argument with no shell
	cmd := exec.CommandContext(context.Background(), "git", "diff", "--unified=0", "--no-color", "--no-ext-diff",
		base, "--", "*.go")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s: %w", base, err)
	}
	return bytes.NewReader(out), nil
}

func run(args []string, stdout io.Writer, diff func(base string) (io.Reader, error)) error {
	if len(args) == 0 || (args[0] != "floor" && args[0] != "diff") {
		return errors.New("usage: covercheck floor|diff -profile FILE [-base REF] [-config FILE] [-gomod FILE]")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	profilePath := fs.String("profile", "coverage/cover.out", "cover profile")
	configPath := fs.String("config", "ci/coverage.json", "rules")
	gomod := fs.String("gomod", "go.mod", "go.mod of the module")
	base := fs.String("base", "origin/main", "git ref to compare with (diff)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	var cfg config
	if err := cliutil.ReadJSON(*configPath, &cfg); err != nil {
		return err
	}
	profile, err := coverage.Load(*profilePath, *gomod)
	if err != nil {
		return err
	}
	if args[0] == "floor" {
		return floor(stdout, profile, cfg)
	}
	r, err := diff(*base)
	if err != nil {
		return err
	}
	return changed(stdout, profile, r, *base, cfg)
}

func floor(w io.Writer, p *coverage.Profile, cfg config) error {
	fmt.Fprintln(w, "### Coverage\n\n| Package | Statements | Covered |\n|---|---:|---:|")
	for _, pkg := range p.ByPackage() {
		fmt.Fprintf(w, "| `%s` | %d | %.1f%% |\n", pkg.Package, pkg.Total, pkg.Percent())
	}
	total := p.Total()
	fmt.Fprintf(w, "| **All** | %d | **%.1f%%** |\n\n", total.Total, total.Percent())
	if total.Percent() < cfg.FloorPercent {
		fmt.Fprintf(w, "Coverage %.1f%% is under the floor of %.1f%% (ci/coverage.json).\n", total.Percent(), cfg.FloorPercent)
		return errFailed
	}
	fmt.Fprintf(w, "The floor is %.1f%%.\n", cfg.FloorPercent)
	return nil
}

func changed(w io.Writer, p *coverage.Profile, diff io.Reader, base string, cfg config) error {
	var childOnly []string
	lines, err := coverage.ParseDiff(diff, func(f string) bool {
		if slices.Contains(cfg.ChildOnlyFiles, f) {
			if !slices.Contains(childOnly, f) {
				childOnly = append(childOnly, f)
			}
			return false
		}
		return strings.HasSuffix(f, ".go") && !strings.HasSuffix(f, "_test.go")
	})
	if err != nil {
		return err
	}
	d := p.Diff(lines)
	fmt.Fprintf(w, "### Changed-line coverage against `%s`\n\n%d of %d changed code lines run in a test: %.1f%%.\n",
		base, d.Covered, d.Total, d.Percent())
	for _, f := range childOnly {
		fmt.Fprintf(w, "\nNot counted: `%s` runs only in a child process (childOnlyFiles).\n", f)
	}
	listed := 0
files:
	for _, file := range slices.Sorted(maps.Keys(d.Uncovered)) {
		for _, r := range coverage.Ranges(d.Uncovered[file]) {
			if listed == 0 {
				fmt.Fprintln(w, "\nNot run by any test:")
			}
			if listed == cfg.MaxListedRanges {
				fmt.Fprintln(w, "- and more")
				break files
			}
			fmt.Fprintf(w, "- `%s:%s`\n", file, r)
			listed++
		}
	}
	if d.Percent() < cfg.ChangedLinesMinPercent {
		fmt.Fprintf(w, "\nUnder the minimum of %.0f%% (ci/coverage.json).\n", cfg.ChangedLinesMinPercent)
		return errFailed
	}
	return nil
}
