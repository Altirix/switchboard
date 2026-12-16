// Package docslint checks the human docs against the writing rules (docs/developer-guide.md, section 7):
// short sentences, no banned characters, and relative links that point to a file that exists.
package docslint

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Config holds the rules. ci/docs-lint.json holds the values.
type Config struct {
	Files            []string `json:"files"`
	MaxSentenceWords int      `json:"maxSentenceWords"`
	Banned           []Banned `json:"banned"`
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
)

// Check reads every file that the config's patterns match, below root.
func Check(root string, cfg Config) ([]Finding, error) {
	var out []Finding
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
		}
	}
	return out, nil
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
