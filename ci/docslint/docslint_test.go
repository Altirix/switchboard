package docslint

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

var cfg = Config{MaxSentenceWords: 5, Banned: []Banned{{Text: "\u2014", Reason: "no em dashes"}}}

func rules(fs []Finding) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Rule+"@"+strconv.Itoa(f.Line))
	}
	return out
}

func TestCheckText(t *testing.T) {
	t.Parallel()
	doc := strings.Join([]string{
		"# Title",                            // 1
		"",                                   // 2
		"One two three four five six seven.", // 3: too long
		"Short. Also short: and short.",      // 4
		"```",                                // 5
		"one two three four five six seven \u2014", // 6: code, not checked
		"```",                                 // 7
		"| a | one two three four five six |", // 8: a long cell
		"- one \u2014 two",                    // 9: banned
		"",                                    // 10
		"[a](missing.md) [b](ok.md#x) [c](https://x.org).", // 11: one missing file
		"", // 12
		"Code `a b c d e f g` counts as one word.", // 13: the code span is one word, so 6 words
	}, "\n")
	got := CheckText("d.md", doc, cfg, func(target string) bool { return target == "ok.md" })
	want := []string{"sentence@3", "sentence@8", "banned@9", "link@11", "sentence@13"}
	if g := rules(got); !reflect.DeepEqual(g, want) {
		t.Fatalf("findings = %v\n%v", g, got)
	}
}

func TestLongSentenceAcrossLines(t *testing.T) {
	t.Parallel()
	got := CheckText("d.md", "One two three\nfour five six.\n\n1. one two three four five six\n~~~\nx\n~~~\n", cfg, nil)
	if g := rules(got); !reflect.DeepEqual(g, []string{"sentence@1", "sentence@4"}) {
		t.Fatalf("findings = %v", g)
	}
}

func TestHTMLChecksOnlyAltText(t *testing.T) {
	t.Parallel()
	doc := "<p align=\"center\">\n  <img src=\"a.png\" width=\"190\" alt=\"Short alt.\">\n" +
		"  <img src=\"b.png\" alt=\"One two three four five six.\">\n</p>\n"
	if g := rules(CheckText("d.md", doc, cfg, nil)); !reflect.DeepEqual(g, []string{"sentence@3"}) {
		t.Fatalf("findings = %v", g)
	}
}

func TestKeyAndString(t *testing.T) {
	t.Parallel()
	f := Finding{File: "d.md", Line: 3, Rule: "sentence", Text: "9 words, the limit is 5: \"a b\"..."}
	if f.Key() != `d.md: sentence: "a b"...` {
		t.Fatalf("Key() = %q", f.Key())
	}
	if f.String() != `d.md:3: sentence: 9 words, the limit is 5: "a b"...` {
		t.Fatalf("String() = %q", f.String())
	}
	link := Finding{File: "d.md", Rule: "link", Text: "x.md does not exist"}
	if link.Key() != "d.md: link: x.md does not exist" {
		t.Fatalf("Key() = %q", link.Key())
	}
}

func TestCompare(t *testing.T) {
	t.Parallel()
	a := Finding{File: "a.md", Rule: "link", Text: "x"}
	b := Finding{File: "b.md", Rule: "link", Text: "y"}
	fresh, stale := Compare([]Finding{a, a, b}, []string{a.Key(), "gone"})
	if !reflect.DeepEqual(fresh, []Finding{a, b}) || !reflect.DeepEqual(stale, []string{"gone"}) {
		t.Fatalf("fresh %v, stale %v", fresh, stale)
	}
}

func TestCheckFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "See [guide](docs/guide.md) and [gone](docs/gone.md).\n")
	write("docs/guide.md", "Back to [readme](../README.md).\n")
	got, err := Check(dir, Config{Files: []string{"README.md", "docs/*.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "docs/gone.md does not exist" {
		t.Fatalf("findings = %v", got)
	}
	if _, err := Check(dir, Config{Files: []string{"nothing/*.md"}}); err == nil {
		t.Fatal("a pattern that matches nothing gave no error")
	}
	if _, err := Check(dir, Config{Files: []string{"["}}); err == nil {
		t.Fatal("a bad pattern gave no error")
	}
}

// checkDoc checks one document d.md in a folder that also has the test TestReal.
func checkDoc(t *testing.T, text string, examples ...Example) []Finding {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"d.md": text, "a_test.go": "package a\n\nfunc TestReal(t *testing.T) {}\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Check(dir, Config{Files: []string{"d.md"}, Examples: examples})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestATestThatADocumentNamesMustExist(t *testing.T) {
	t.Parallel()

	got := checkDoc(t, "| Rule | `TestReal` and `TestGone` |\n")

	if len(got) != 1 || got[0].Rule != "test" || got[0].Text != "TestGone does not exist" {
		t.Errorf("findings = %v, want TestGone only", got)
	}
}

func TestAnExampleMustHoldTheLinesThatKeepItSafe(t *testing.T) {
	t.Parallel()
	rule := Example{Holds: "auth /", Needs: []string{"clear key;", "set user;"}, Reason: "the key leaks"}
	doc := "auth / in the text is no example.\n\n```\nauth /a;\nclear key;\nset user;\n```\n\n~~~\nother\n~~~\n\n```nginx\nauth /b;\nset user;\n```\n"

	got := checkDoc(t, doc, rule)

	if len(got) != 1 || got[0].Rule != "example" || got[0].Line != 13 || got[0].Text != `no "clear key;": the key leaks` {
		t.Errorf("findings = %v, want the missing line of the block at line 13", got)
	}
}
