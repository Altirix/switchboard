// Command mutation splits the release mutation run into shards that run at the same time, and merges their reports
// (docs/developer-guide.md, section 6). The shards are in ci/mutation-shards.json, and the thresholds in
// .gremlins.yaml.
//
//	mutation names [-config ci/mutation-shards.json]
//	mutation plan [-config ci/mutation-shards.json] <changed Go file>...
//	mutation shard [-config ci/mutation-shards.json] <name> <package pattern>...
//	mutation merge [-config ci/mutation-shards.json] [-thresholds .gremlins.yaml] [-partial] -o <out.json> <dir>
//
// names prints the shard names as a JSON list, for a workflow matrix. plan prints, in the same form, only the shards
// that take one of the given files, as paths from the module root. A pull request runs only those. shard prints the gremlins arguments of one
// shard: an -E for each file that another part takes, then its packages. The shard without paths takes every package
// of the patterns that no other shard takes. A shard with "parts": N splits its one package into N shards, <name>-1
// to <name>-N, by the number of mutants in its files. merge reads the report mutation-<name>.json of each shard from
// dir, writes their sum, and fails when the sum is under a threshold. With -partial, a shard without a report is left
// out, because plan did not run it.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Altirix/switchboard/ci/cliutil"
	"github.com/Altirix/switchboard/internal/guard"
)

// errFailed is a merged score under a threshold. The report says which.
var errFailed = errors.New("under a threshold")

func main() {
	cliutil.Exit("mutation", run(context.Background(), os.Args[1:], ".", os.Stdout), errFailed)
}

// shard is a part of the run: the packages of its paths, or with no paths, every package that no other shard takes.
// Parts above 1 splits its one package into that many shards. part is the number of one of them, from 1.
type shard struct {
	Name  string   `json:"name"`
	Paths []string `json:"paths"`
	Parts int      `json:"parts,omitempty"`
	part  int
}

type shardsConfig struct {
	Shards []shard `json:"shards"`
}

func run(ctx context.Context, args []string, dir string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: mutation names|shard|merge [flags]")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	configPath := f.String("config", "ci/mutation-shards.json", "the shards")
	thresholds := f.String("thresholds", ".gremlins.yaml", "the gremlins config with the thresholds")
	outPath := f.String("o", "", "the merged report")
	partial := f.Bool("partial", false, "leave out a shard that has no report")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	var cfg shardsConfig
	if err := cliutil.ReadJSON(filepath.Join(dir, *configPath), &cfg); err != nil {
		return err
	}
	if err := cfg.check(); err != nil {
		return err
	}
	switch args[0] {
	case "names":
		jobs := cfg.jobs()
		names := make([]string, len(jobs))
		for i, s := range jobs {
			names[i] = s.Name
		}
		return printList(out, names)
	case "plan":
		names, err := cfg.plan(dir, f.Args())
		if err != nil {
			return err
		}
		return printList(out, names)
	case "shard":
		if f.NArg() < 2 {
			return errors.New("usage: mutation shard <name> <package patterns>")
		}
		paths, err := cfg.paths(f.Arg(0), func() ([]string, error) { return listPackages(ctx, dir, f.Args()[1:]) })
		if err != nil {
			return err
		}
		excludes, err := cfg.excludes(f.Arg(0), dir)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, strings.Join(append(excludes, paths...), " "))
		return err
	case "merge":
		if *outPath == "" || f.NArg() != 1 {
			return errors.New("usage: mutation merge -o <out.json> <dir>")
		}
		return merge(cfg, filepath.Join(dir, f.Arg(0)), filepath.Join(dir, *thresholds), filepath.Join(dir, *outPath), *partial, out)
	}
	return fmt.Errorf("unknown command %q: want names, plan, shard or merge", args[0])
}

// printList prints shard names as a JSON list on one line, for a workflow matrix.
func printList(out io.Writer, names []string) error {
	b, err := json.Marshal(names)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(b))
	return err
}

// check refuses a config with no shards, a name twice, not exactly one shard without paths, or parts that do not
// split one package.
func (c shardsConfig) check() error {
	for _, s := range c.Shards {
		if s.Parts != 0 && (s.Parts < 2 || len(s.Paths) != 1 || strings.HasSuffix(s.Paths[0], "/...")) {
			return fmt.Errorf("shard %q: parts need 2 or more, and one package path without a /... pattern", s.Name)
		}
	}
	seen, rest := map[string]bool{}, 0
	for _, s := range c.jobs() {
		if s.Name == "" || seen[s.Name] {
			return fmt.Errorf("shard name %q is empty or used twice", s.Name)
		}
		seen[s.Name] = true
		if len(s.Paths) == 0 {
			rest++
		}
	}
	if rest != 1 {
		return fmt.Errorf("%d shards have no paths: want exactly one, which takes the other packages", rest)
	}
	return nil
}

// jobs gives the shards as they run, each part of a split shard on its own.
func (c shardsConfig) jobs() []shard {
	var out []shard
	for _, s := range c.Shards {
		if s.Parts < 2 {
			out = append(out, s)
			continue
		}
		for p := 1; p <= s.Parts; p++ {
			out = append(out, shard{Name: fmt.Sprintf("%s-%d", s.Name, p), Paths: s.Paths, Parts: s.Parts, part: p})
		}
	}
	return out
}

// job finds a shard as it runs, by its name.
func (c shardsConfig) job(name string) (shard, error) {
	jobs := c.jobs()
	i := slices.IndexFunc(jobs, func(s shard) bool { return s.Name == name })
	if i < 0 {
		return shard{}, fmt.Errorf("no shard %q", name)
	}
	return jobs[i], nil
}

// paths gives the packages of a shard. The shard without paths gets every listed package that no other shard takes.
func (c shardsConfig) paths(name string, list func() ([]string, error)) ([]string, error) {
	s, err := c.job(name)
	if err != nil {
		return nil, err
	}
	if len(s.Paths) > 0 {
		return s.Paths, nil
	}
	all, err := list()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, pkg := range all {
		if !slices.ContainsFunc(c.Shards, func(s shard) bool { return slices.ContainsFunc(s.Paths, func(p string) bool { return covers(p, pkg) }) }) {
			out = append(out, pkg)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("shard %q has no packages", name)
	}
	return out, nil
}

// plan gives the names of the shards, as they run, that take one of the files. A part takes only the files that its
// split gives it. The list is never nil, so that it prints as [] for a workflow matrix.
func (c shardsConfig) plan(dir string, files []string) ([]string, error) {
	names := []string{}
	for _, s := range c.jobs() {
		var part []string
		if s.part > 0 {
			parts, err := split(filepath.Join(dir, s.Paths[0]), s.Parts)
			if err != nil {
				return nil, err
			}
			part = parts[s.part-1]
		}
		if slices.ContainsFunc(files, func(file string) bool { return c.takes(s, part, file) }) {
			names = append(names, s.Name)
		}
	}
	return names, nil
}

// takes reports whether a shard takes a file. part is the file list of a part, or nil for a shard that is not split.
func (c shardsConfig) takes(s shard, part []string, file string) bool {
	file = filepath.ToSlash(filepath.Clean(file))
	pkg := "./" + path.Dir(file)
	inPaths := func(s shard) bool { return slices.ContainsFunc(s.Paths, func(p string) bool { return covers(p, pkg) }) }
	switch {
	case len(s.Paths) == 0:
		return !slices.ContainsFunc(c.Shards, inPaths)
	case part != nil:
		return inPaths(s) && slices.Contains(part, path.Base(file))
	}
	return inPaths(s)
}

// excludes gives the gremlins -E arguments of a part: one for each file of its package that another part takes.
// Gremlins matches them against the file's path in the package.
func (c shardsConfig) excludes(name, dir string) ([]string, error) {
	s, err := c.job(name)
	if err != nil || s.part == 0 {
		return nil, err
	}
	parts, err := split(filepath.Join(dir, s.Paths[0]), s.Parts)
	if err != nil {
		return nil, err
	}
	var out []string
	for p, files := range parts {
		if p+1 == s.part {
			continue
		}
		for _, f := range files {
			out = append(out, "-E", "^"+regexp.QuoteMeta(f)+"$")
		}
	}
	return out, nil
}

// split shares the Go files of a package, less its tests, among n parts of about the same number of mutants. The
// heaviest file goes first, to the lightest part, so each run gives the same split.
func split(pkg string, n int) ([][]string, error) {
	dir := os.DirFS(pkg)
	entries, err := fs.ReadDir(dir, ".")
	if err != nil {
		return nil, err
	}
	type file struct {
		name   string
		weight int
	}
	var files []file
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := fs.ReadFile(dir, e.Name())
		if err != nil {
			return nil, err
		}
		files = append(files, file{e.Name(), sites(src)})
	}
	if len(files) < n {
		return nil, fmt.Errorf("%s has %d Go files, too few for %d parts", pkg, len(files), n)
	}
	slices.SortFunc(files, func(a, b file) int { return cmp.Or(cmp.Compare(b.weight, a.weight), cmp.Compare(a.name, b.name)) })
	parts, weights := make([][]string, n), make([]int, n)
	for _, f := range files {
		i := slices.Index(weights, slices.Min(weights))
		parts[i] = append(parts[i], f.name)
		weights[i] += f.weight
	}
	return parts, nil
}

// mutable holds the tokens that gremlins mutates by default: arithmetic, comparisons, increments and negations.
var mutable = map[token.Token]bool{
	token.ADD: true, token.SUB: true, token.MUL: true, token.QUO: true, token.REM: true,
	token.LSS: true, token.LEQ: true, token.GTR: true, token.GEQ: true, token.EQL: true, token.NEQ: true,
	token.INC: true, token.DEC: true,
}

// sites counts the tokens of a Go file that gremlins can mutate. The count stands in for the number of mutants.
// Comments and strings hold none.
func sites(src []byte) int {
	var s scanner.Scanner
	s.Init(token.NewFileSet().AddFile("", -1, len(src)), src, nil, 0)
	n := 0
	for {
		_, tok, _ := s.Scan()
		if tok == token.EOF {
			return n
		}
		if mutable[tok] {
			n++
		}
	}
}

// covers reports whether a path such as ./internal/gateway or ./internal/cap/... takes the package ./dir.
func covers(path, pkg string) bool {
	if base, ok := strings.CutSuffix(path, "/..."); ok {
		return pkg == base || strings.HasPrefix(pkg, base+"/")
	}
	return pkg == path
}

// listPackages gives the packages of the patterns as ./dir paths from dir.
func listPackages(ctx context.Context, dir string, patterns []string) ([]string, error) {
	// The patterns come from the Makefile.
	cmd := guard.Command(ctx, os.Environ(), "go", append([]string{"list", "-f", "{{.Dir}}"}, patterns...)...)
	cmd.Dir = dir
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for line := range strings.Lines(string(b)) {
		rel, err := filepath.Rel(root, strings.TrimSpace(line))
		if err != nil {
			return nil, err
		}
		out = append(out, "./"+filepath.ToSlash(rel))
	}
	return out, nil
}

// report is the part of a gremlins JSON report that the merge sums.
type report struct {
	TestEfficacy      float64 `json:"test_efficacy"`
	MutationsCoverage float64 `json:"mutations_coverage"`
	Total             int     `json:"mutants_total"`
	Killed            int     `json:"mutants_killed"`
	Lived             int     `json:"mutants_lived"`
	NotViable         int     `json:"mutants_not_viable"`
	NotCovered        int     `json:"mutants_not_covered"`
	TimedOut          int     `json:"mutants_timed_out"`
	RunTimedOut       int     `json:"mutants_run_timed_out"`
	Errored           int     `json:"mutants_errored"`
}

func (r *report) add(o report) {
	r.Total += o.Total
	r.Killed += o.Killed
	r.Lived += o.Lived
	r.NotViable += o.NotViable
	r.NotCovered += o.NotCovered
	r.TimedOut += o.TimedOut
	r.RunTimedOut += o.RunTimedOut
	r.Errored += o.Errored
}

// score sets the two percents as gremlins counts them: efficacy is killed of tested, coverage is tested of covered
// and not covered. Timed out mutants count in neither.
func (r *report) score() {
	r.TestEfficacy, r.MutationsCoverage = percent(r.Killed, r.Killed+r.Lived), percent(r.Killed+r.Lived, r.Killed+r.Lived+r.NotCovered)
}

func percent(n, of int) float64 {
	if of == 0 {
		return 100
	}
	return float64(n) * 100 / float64(of)
}

func merge(cfg shardsConfig, dir, thresholdsPath, outPath string, partial bool, out io.Writer) error {
	efficacy, coverage, err := readThresholds(thresholdsPath)
	if err != nil {
		return err
	}
	var sum report
	fmt.Fprintln(out, "| Shard | Killed | Lived | Not covered | Efficacy |\n|---|---:|---:|---:|---:|")
	for _, s := range cfg.jobs() {
		var r report
		err := cliutil.ReadJSON(filepath.Join(dir, "mutation-"+s.Name+".json"), &r)
		if partial && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("shard %s: %w", s.Name, err)
		}
		fmt.Fprintf(out, "| %s | %d | %d | %d | %.2f%% |\n", s.Name, r.Killed, r.Lived, r.NotCovered, r.TestEfficacy)
		sum.add(r)
	}
	sum.score()
	fmt.Fprintf(out, "| **All** | %d | %d | %d | **%.2f%%** |\n\n", sum.Killed, sum.Lived, sum.NotCovered, sum.TestEfficacy)
	if err := cliutil.WriteJSON(outPath, sum); err != nil {
		return err
	}
	failed := false
	for _, c := range []struct {
		name      string
		got, want float64
	}{{"Test efficacy", sum.TestEfficacy, efficacy}, {"Mutant coverage", sum.MutationsCoverage, coverage}} {
		verdict := "passes"
		if c.got < c.want {
			verdict, failed = "is under", true
		}
		fmt.Fprintf(out, "%s %.2f%% %s the threshold of %.0f%%.\n", c.name, c.got, verdict, c.want)
	}
	if failed {
		return errFailed
	}
	return nil
}

// readThresholds reads efficacy and mutant-coverage from the threshold block of a gremlins config.
func readThresholds(path string) (efficacy, coverage float64, err error) {
	f, err := os.Open(path) //nolint:gosec // the path the Makefile gives
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	found := map[string]float64{}
	for s := bufio.NewScanner(f); s.Scan(); {
		key, value, ok := strings.Cut(strings.TrimSpace(s.Text()), ":")
		if ok && (key == "efficacy" || key == "mutant-coverage") {
			v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				return 0, 0, fmt.Errorf("%s: %s: %w", path, key, err)
			}
			found[key] = v
		}
	}
	if len(found) != 2 {
		return 0, 0, fmt.Errorf("%s: want threshold efficacy and mutant-coverage", path)
	}
	return found["efficacy"], found["mutant-coverage"], nil
}
