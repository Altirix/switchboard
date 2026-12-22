// Package docslint checks the human docs against the writing rules (docs/developer-guide.md, section 7):
// short sentences, no banned characters, relative links that point to a file that exists, and tests that exist. An
// example that people copy must hold the lines that keep it safe.
package docslint

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Config holds the rules. ci/docs-lint.json holds the values.
type Config struct {
	Files            []string  `json:"files"`
	MaxSentenceWords int       `json:"maxSentenceWords"`
	Banned           []Banned  `json:"banned"`
	Examples         []Example `json:"examples"`
}

// Example is a rule for the code blocks that hold a text: they must hold each line of Needs too.
type Example struct {
	Holds  string   `json:"holds"`
	Needs  []string `json:"needs"`
	Reason string   `json:"reason"`
}

// Banned is a string that may not appear outside code.
type Banned struct {
	Text   string `json:"text"`
	Reason string `json:"reason"`
}

// Finding is one broken rule.
type Finding struct {
	File string
	Line int
	Rule string
	Text string
}

// Key names a finding without its line number, so that a baseline entry survives edits above it.
func (f Finding) Key() string {
	text := f.Text
	if f.Rule == "sentence" {
		_, text, _ = strings.Cut(text, ": ")
	}
	return f.File + ": " + f.Rule + ": " + text
}

// Compare splits findings into those the baseline does not allow, and baseline keys that no finding uses any more.
func Compare(findings []Finding, baseline []string) (fresh []Finding, stale []string) {
	allowed := map[string]int{}
	for _, k := range baseline {
		allowed[k]++
	}
	for _, f := range findings {
		if allowed[f.Key()] > 0 {
			allowed[f.Key()]--
			continue
		}
		fresh = append(fresh, f)
	}
	for _, k := range baseline {
		if allowed[k] > 0 {
			stale = append(stale, k)
			allowed[k]--
		}
	}
	return fresh, stale
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", f.File, f.Line, f.Rule, f.Text)
}

var (
	linkRE      = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	codeSpanRE  = regexp.MustCompile("`[^`]*`")
	sentenceEnd = regexp.MustCompile(`[.!?:](\s+|$)`)
	schemeRE    = regexp.MustCompile(`^[a-z][a-z0-9+.-]*:`)
	altRE       = regexp.MustCompile(`\balt="([^"]*)"`)
	testRE      = regexp.MustCompile("`(Test[A-Z]\\w*)`")
	testFuncRE  = regexp.MustCompile(`(?m)^func (Test[A-Z]\w*)\(`)
)

// Check reads every file that the config's patterns match, below root.
func Check(root string, cfg Config) ([]Finding, error) {
	var out []Finding
	tests, err := testNames(root)
	if err != nil {
		return nil, err
	}
	for _, pattern := range cfg.Files {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", pattern, err)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("pattern %q matches no file", pattern)
		}
		for _, file := range matches {
			text, err := os.ReadFile(file) //nolint:gosec // files of this repository, from the config
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", file, err)
			}
			rel, _ := filepath.Rel(root, file)
			out = append(out, CheckText(rel, string(text), cfg, func(target string) bool {
				_, err := os.Stat(filepath.Join(filepath.Dir(file), target))
				return err == nil
			})...)
			out = append(out, checkTests(rel, string(text), tests)...)
			out = append(out, checkExamples(rel, string(text), cfg.Examples)...)
		}
	}
	return out, nil
}

// testNames gives the names of the Go tests below root.
func testNames(root string) (map[string]bool, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names := map[string]bool{}
	err = fs.WalkDir(dir.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return err
		}
		text, err := dir.ReadFile(path)
		for _, m := range testFuncRE.FindAllSubmatch(text, -1) {
			names[string(m[1])] = true
		}
		return err
	})
	return names, err
}

// checkTests finds the tests that a document names and that are gone. A rule that names its test then cannot lose it
// without a change of the rule.
func checkTests(file, text string, tests map[string]bool) []Finding {
	var out []Finding
	for _, block := range blocks(text) {
		for _, m := range testRE.FindAllStringSubmatch(block.text, -1) {
			if !tests[m[1]] {
				out = append(out, Finding{file, block.line, "test", m[1] + " does not exist"})
			}
		}
	}
	return out
}

// checkExamples checks the code blocks of a document.
func checkExamples(file, text string, rules []Example) []Finding {
	var out []Finding
	for _, code := range fences(text) {
		for _, rule := range rules {
			if !strings.Contains(code.text, rule.Holds) {
				continue
			}
			for _, need := range rule.Needs {
				if !strings.Contains(code.text, need) {
					out = append(out, Finding{file, code.line, "example", fmt.Sprintf("no %q: %s", need, rule.Reason)})
				}
			}
		}
	}
	return out
}

// fences gives the code blocks of a document, each with the line that starts it.
func fences(text string) []block {
	var out []block
	open := ""
	for i, line := range strings.Split(text, "\n") {
		marker := fenceMarker(strings.TrimSpace(line))
		switch {
		case open == "" && marker != "":
			open = marker
			out = append(out, block{line: i + 1})
		case open != "" && marker == open:
			open = ""
		case open != "":
			out[len(out)-1].text += line + "\n"
		}
	}
	return out
}

// CheckText checks one Markdown document. exists reports whether a relative link target is there.
func CheckText(file, text string, cfg Config, exists func(target string) bool) []Finding {
	var out []Finding
	for _, block := range blocks(text) {
		for _, b := range cfg.Banned {
			if strings.Contains(block.text, b.Text) {
				out = append(out, Finding{file, block.line, "banned", fmt.Sprintf("%q: %s", b.Text, b.Reason)})
			}
		}
		for _, m := range linkRE.FindAllStringSubmatch(block.text, -1) {
			target, _, _ := strings.Cut(m[1], "#")
			if target != "" && !schemeRE.MatchString(target) && !exists(target) {
				out = append(out, Finding{file, block.line, "link", target + " does not exist"})
			}
		}
		if cfg.MaxSentenceWords > 0 {
			out = append(out, longSentences(file, block, cfg.MaxSentenceWords)...)
		}
	}
	return out
}

type block struct {
	line int
	text string
}

// blocks splits a document into paragraphs, list items, headings and table cells, without code. An HTML line is
// not prose: only the alt texts of its images are checked, each as a block of its own.
func blocks(text string) []block {
	var out []block
	var cur *block
	flush := func() {
		if cur != nil {
			out = append(out, *cur)
			cur = nil
		}
	}
	fence := ""
	for i, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if marker := fenceMarker(trimmed); marker != "" && (fence == "" || marker == fence) {
			flush()
			if fence == "" {
				fence = marker
			} else {
				fence = ""
			}
			continue
		}
		switch {
		case fence != "":
		case trimmed == "":
			flush()
		case strings.HasPrefix(trimmed, "|"):
			flush()
			for _, cell := range strings.Split(strings.Trim(trimmed, "|"), "|") {
				out = append(out, block{i + 1, strings.TrimSpace(cell)})
			}
		case strings.HasPrefix(trimmed, "<"):
			flush()
			for _, m := range altRE.FindAllStringSubmatch(trimmed, -1) {
				out = append(out, block{i + 1, m[1]})
			}
		case strings.HasPrefix(trimmed, "#"), isListItem(trimmed):
			flush()
			cur = &block{i + 1, trimmed}
		case cur == nil:
			cur = &block{i + 1, trimmed}
		default:
			cur.text += " " + trimmed
		}
	}
	flush()
	return out
}

func fenceMarker(trimmed string) string {
	for _, m := range []string{"```", "~~~"} {
		if strings.HasPrefix(trimmed, m) {
			return m
		}
	}
	return ""
}

func isListItem(trimmed string) bool {
	if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
		return true
	}
	digits := len(trimmed) - len(strings.TrimLeft(trimmed, "0123456789"))
	return digits > 0 && strings.HasPrefix(trimmed[digits:], ". ")
}

func longSentences(file string, b block, limit int) []Finding {
	var out []Finding
	text := codeSpanRE.ReplaceAllString(b.text, "code")
	for _, sentence := range sentenceEnd.Split(text, -1) {
		words := strings.Fields(sentence)
		if len(words) > limit {
			out = append(out, Finding{file, b.line, "sentence", fmt.Sprintf("%d words, the limit is %d: %q...",
				len(words), limit, strings.Join(words[:min(8, len(words))], " "))})
		}
	}
	return out
}
