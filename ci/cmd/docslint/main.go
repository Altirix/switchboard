// Command docslint checks the docs against ci/docs-lint.json. It prints one line for each finding and exits 1
// when there is one.
//
//	docslint [-config ci/docs-lint.json] [-baseline ci/docs-lint-baseline.json] [-root .]
//	docslint -write-baseline
//
// The baseline lists findings that were there before the rule. It may only shrink: a new finding fails, and so does a
// baseline entry that no longer matches. -write-baseline writes the current findings to it.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Altirix/switchboard/ci/docslint"
)

var errFindings = errors.New("docs break the writing rules")

func main() {
	err := run(os.Args[1:], os.Stdout)
	switch {
	case errors.Is(err, errFindings):
		os.Exit(1)
	case err != nil:
		fmt.Fprintln(os.Stderr, "docslint:", err)
		os.Exit(2)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("docslint", flag.ContinueOnError)
	configPath := fs.String("config", "ci/docs-lint.json", "rules")
	root := fs.String("root", ".", "repository root")
	baselinePath := fs.String("baseline", "ci/docs-lint-baseline.json", "findings allowed for now")
	write := fs.Bool("write-baseline", false, "write the current findings to the baseline")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var cfg docslint.Config
	if err := readJSON(*configPath, &cfg); err != nil {
		return err
	}
	findings, err := docslint.Check(*root, cfg)
	if err != nil {
		return err
	}
	if *write {
		return writeBaseline(*baselinePath, findings)
	}
	var base baseline
	if err := readJSON(*baselinePath, &base); err != nil {
		return err
	}
	fresh, stale := docslint.Compare(findings, base.Allowed)
	for _, f := range fresh {
		fmt.Fprintln(stdout, f)
	}
	for _, k := range stale {
		fmt.Fprintf(stdout, "fixed, remove it from the baseline: %s\n", k)
	}
	if len(fresh)+len(stale) > 0 {
		fmt.Fprintf(stdout, "%d new findings, %d stale baseline entries (docs/developer-guide.md, section 7)\n", len(fresh), len(stale))
		return errFindings
	}
	return nil
}

type baseline struct {
	Doc     string   `json:"_doc"`
	Allowed []string `json:"allowed"`
}

func writeBaseline(path string, findings []docslint.Finding) error {
	b := baseline{Doc: "Doc findings from before the rule (docs/developer-guide.md, section 7). It may only shrink. Do not add to it by hand.", Allowed: []string{}}
	for _, f := range findings {
		b.Allowed = append(b.Allowed, f.Key())
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return fmt.Errorf("encode baseline: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil { //nolint:gosec // a file of the repository
		return fmt.Errorf("write baseline: %w", err)
	}
	return nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
