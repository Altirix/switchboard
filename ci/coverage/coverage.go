// Package coverage reads a Go cover profile and measures it: total and per package, and for the lines that a
// change adds (docs/developer-guide.md, section 5).
package coverage

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Block is one block of a cover profile: a range of lines with its statement count.
type Block struct {
	File       string // repository path, such as internal/gate/gate.go
	Start, End int    // first and last line
	Statements int
	Covered    bool
}

// Profile holds the blocks of a cover profile. A block that several test binaries report is kept once, covered when
// any of them ran it.
type Profile struct {
	Blocks []Block
}

// Parse reads a profile that `go test -coverprofile` wrote. Module is the module path of go.mod: Parse removes it
// from the file names, so that they are repository paths.
func Parse(r io.Reader, module string) (*Profile, error) {
	merged := map[string]*Block{}
	var order []string
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if n == 1 && strings.HasPrefix(line, "mode:") || line == "" {
			continue
		}
		b, key, err := parseLine(line, module)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		if old, ok := merged[key]; ok {
			old.Covered = old.Covered || b.Covered
			continue
		}
		merged[key] = &b
		order = append(order, key)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read profile: %w", err)
	}
	p := &Profile{Blocks: make([]Block, 0, len(order))}
	for _, key := range order {
		p.Blocks = append(p.Blocks, *merged[key])
	}
	return p, nil
}

// Load reads the profile at profilePath, with the module path of the go.mod file at gomod.
func Load(profilePath, gomod string) (*Profile, error) {
	mod, err := os.ReadFile(gomod) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return nil, err
	}
	module := ""
	for line := range strings.SplitSeq(string(mod), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			module = strings.TrimSpace(m)
		}
	}
	if module == "" {
		return nil, fmt.Errorf("%s has no module line", gomod)
	}
	f, err := os.Open(profilePath) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return Parse(f, module)
}

// parseLine reads "file:startLine.startCol,endLine.endCol statements count".
func parseLine(line, module string) (b Block, key string, err error) {
	file, rest, ok := strings.Cut(line, ":")
	fields := strings.Fields(rest)
	if !ok || len(fields) != 3 {
		return b, "", fmt.Errorf("not a profile line: %q", line)
	}
	start, end, ok := strings.Cut(fields[0], ",")
	if !ok {
		return b, "", fmt.Errorf("no range in %q", line)
	}
	nums := make([]int, 0, 4)
	for _, s := range []string{lineOf(start), lineOf(end), fields[1], fields[2]} {
		v, err := strconv.Atoi(s)
		if err != nil {
			return b, "", fmt.Errorf("not a number in %q: %w", line, err)
		}
		nums = append(nums, v)
	}
	b = Block{
		File:  strings.TrimPrefix(strings.TrimPrefix(file, module), "/"),
		Start: nums[0], End: nums[1], Statements: nums[2], Covered: nums[3] > 0,
	}
	return b, file + ":" + fields[0], nil
}

func lineOf(pos string) string {
	l, _, _ := strings.Cut(pos, ".")
	return l
}

// Ratio is a count of covered statements or lines out of a total.
type Ratio struct {
	Covered, Total int
}

// Percent is the covered share. A total of zero is 100%: nothing could be missed.
func (r Ratio) Percent() float64 {
	if r.Total == 0 {
		return 100
	}
	return 100 * float64(r.Covered) / float64(r.Total)
}

func (r *Ratio) add(b Block) {
	r.Total += b.Statements
	if b.Covered {
		r.Covered += b.Statements
	}
}

// Total is the statement coverage of the whole profile.
func (p *Profile) Total() Ratio {
	var r Ratio
	for _, b := range p.Blocks {
		r.add(b)
	}
	return r
}

// PackageRatio is the statement coverage of one package folder.
type PackageRatio struct {
	Package string
	Ratio
}

// ByPackage gives the statement coverage of each package folder, sorted by name.
func (p *Profile) ByPackage() []PackageRatio {
	m := map[string]*Ratio{}
	for _, b := range p.Blocks {
		dir := path.Dir(b.File)
		if m[dir] == nil {
			m[dir] = &Ratio{}
		}
		m[dir].add(b)
	}
	out := make([]PackageRatio, 0, len(m))
	for _, dir := range slices.Sorted(maps.Keys(m)) {
		out = append(out, PackageRatio{dir, *m[dir]})
	}
	return out
}

// Lines is a set of line numbers in each file.
type Lines map[string]map[int]bool

// ChangedLines is the result of Diff: the changed lines that are code, and those of them that no test ran.
type ChangedLines struct {
	Ratio
	Uncovered Lines
}

// Diff measures the changed lines. A changed line counts when a block of the profile holds it, so that comments,
// blank lines and declarations do not count. A line is covered when any block that holds it ran.
func (p *Profile) Diff(changed Lines) ChangedLines {
	out := ChangedLines{Uncovered: Lines{}}
	byFile := map[string][]Block{}
	for _, b := range p.Blocks {
		byFile[b.File] = append(byFile[b.File], b)
	}
	for file, lines := range changed {
		for line := range lines {
			isCode, covered := lineState(byFile[file], line)
			if !isCode {
				continue
			}
			out.Total++
			if covered {
				out.Covered++
				continue
			}
			if out.Uncovered[file] == nil {
				out.Uncovered[file] = map[int]bool{}
			}
			out.Uncovered[file][line] = true
		}
	}
	return out
}

func lineState(blocks []Block, line int) (isCode, covered bool) {
	for _, b := range blocks {
		if line >= b.Start && line <= b.End && b.Statements > 0 {
			isCode = true
			covered = covered || b.Covered
		}
	}
	return isCode, covered
}

// ParseDiff reads the output of `git diff --unified=0` and returns the lines that the change adds, by file.
// Files whose name does not pass keep are left out.
func ParseDiff(r io.Reader, keep func(file string) bool) (Lines, error) {
	out := Lines{}
	file := ""
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "+++ "):
			file = strings.TrimPrefix(strings.TrimPrefix(line, "+++ "), "b/")
			if file == "/dev/null" || !keep(file) {
				file = ""
			}
		case strings.HasPrefix(line, "@@ ") && file != "":
			start, count, err := hunkRange(line)
			if err != nil {
				return nil, err
			}
			if out[file] == nil {
				out[file] = map[int]bool{}
			}
			for l := start; l < start+count; l++ {
				out[file][l] = true
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read diff: %w", err)
	}
	return out, nil
}

// hunkRange reads the new side of "@@ -a,b +c,d @@". A missing count means one line.
func hunkRange(header string) (start, count int, err error) {
	fields := strings.Fields(header)
	if len(fields) < 3 || !strings.HasPrefix(fields[2], "+") {
		return 0, 0, fmt.Errorf("not a hunk header: %q", header)
	}
	from, n, hasCount := strings.Cut(strings.TrimPrefix(fields[2], "+"), ",")
	if start, err = strconv.Atoi(from); err != nil {
		return 0, 0, fmt.Errorf("hunk header %q: %w", header, err)
	}
	count = 1
	if hasCount {
		if count, err = strconv.Atoi(n); err != nil {
			return 0, 0, fmt.Errorf("hunk header %q: %w", header, err)
		}
	}
	return start, count, nil
}

// Ranges turns a set of lines into sorted "a-b" ranges, for a short report.
func Ranges(lines map[int]bool) []string {
	nums := slices.Sorted(maps.Keys(lines))
	var out []string
	for i := 0; i < len(nums); {
		j := i
		for j+1 < len(nums) && nums[j+1] == nums[j]+1 {
			j++
		}
		if i == j {
			out = append(out, strconv.Itoa(nums[i]))
		} else {
			out = append(out, fmt.Sprintf("%d-%d", nums[i], nums[j]))
		}
		i = j + 1
	}
	return out
}
