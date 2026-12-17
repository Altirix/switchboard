package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const profile = `mode: atomic
example.com/m/pkg/a.go:3.10,5.2 3 1
example.com/m/pkg/a.go:7.10,9.2 1 0
`

func setup(t *testing.T, floor float64) []string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"cover.out":     profile,
		"go.mod":        "module example.com/m\n\ngo 1.27\n",
		"coverage.json": `{"floorPercent": ` + strconv.FormatFloat(floor, 'f', -1, 64) + `, "changedLinesMinPercent": 80, "maxListedRanges": 1}`,
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{
		"-profile", filepath.Join(dir, "cover.out"), "-gomod", filepath.Join(dir, "go.mod"),
		"-config", filepath.Join(dir, "coverage.json"),
	}
}

func noDiff(string) (io.Reader, error) { return nil, errors.New("git must not run") }

func diffOf(text string) func(string) (io.Reader, error) {
	return func(string) (io.Reader, error) { return strings.NewReader(text), nil }
}

func TestFloor(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if err := run(append([]string{"floor"}, setup(t, 70)...), &out, noDiff); err != nil {
		t.Fatalf("75%% over a floor of 70%%: %v", err)
	}
	if !strings.Contains(out.String(), "| `pkg` | 4 | 75.0% |") {
		t.Fatalf("report:\n%s", out.String())
	}
	out.Reset()
	if err := run(append([]string{"floor"}, setup(t, 80)...), &out, noDiff); !errors.Is(err, errFailed) {
		t.Fatalf("75%% under a floor of 80%%: %v", err)
	}
}

func TestDiff(t *testing.T) {
	t.Parallel()
	covered := "+++ b/pkg/a.go\n@@ -0,0 +4 @@\n"
	uncovered := "+++ b/pkg/a.go\n@@ -0,0 +8,2 @@\n+++ b/pkg/a_test.go\n@@ -0,0 +1 @@\n"
	var out bytes.Buffer
	if err := run(append([]string{"diff"}, setup(t, 0)...), &out, diffOf(covered)); err != nil {
		t.Fatalf("covered change: %v\n%s", err, out.String())
	}
	out.Reset()
	err := run(append([]string{"diff"}, setup(t, 0)...), &out, diffOf(uncovered))
	if !errors.Is(err, errFailed) || !strings.Contains(out.String(), "`pkg/a.go:8-9`") {
		t.Fatalf("uncovered change: %v\n%s", err, out.String())
	}
}

// A child process reports no coverage, so the changed lines of a file in childOnlyFiles do not count.
func TestTheChangedLinesOfAChildOnlyFileDoNotCount(t *testing.T) {
	t.Parallel()
	args := setup(t, 0)
	config := `{"changedLinesMinPercent": 80, "maxListedRanges": 1, "childOnlyFiles": ["pkg/child.go"]}`
	if err := os.WriteFile(args[5], []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	withChild := profile + "example.com/m/pkg/child.go:3.10,5.2 2 0\n"
	if err := os.WriteFile(args[1], []byte(withChild), 0o600); err != nil {
		t.Fatal(err)
	}
	diff := "+++ b/pkg/a.go\n@@ -0,0 +4 @@\n+++ b/pkg/child.go\n@@ -0,0 +1,9 @@\n"
	var out bytes.Buffer

	err := run(append([]string{"diff"}, args...), &out, diffOf(diff))

	if err != nil || !strings.Contains(out.String(), "1 of 1 changed code lines") ||
		!strings.Contains(out.String(), "Not counted: `pkg/child.go`") {
		t.Fatalf("err = %v, report:\n%s", err, out.String())
	}
}

func TestBadUse(t *testing.T) {
	t.Parallel()
	args := setup(t, 0)
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"no command", nil},
		{"unknown command", []string{"total"}},
		{"unknown flag", []string{"floor", "-x"}},
		{"missing config", []string{"floor", "-config", filepath.Join(t.TempDir(), "missing")}},
		{"missing profile", append(append([]string{"floor"}, args...), "-profile", filepath.Join(t.TempDir(), "missing"))},
		{"missing go.mod", append(append([]string{"floor"}, args...), "-gomod", filepath.Join(t.TempDir(), "missing"))},
	} {
		if err := run(tt.args, io.Discard, noDiff); err == nil || errors.Is(err, errFailed) {
			t.Errorf("%s: err = %v, want a usage error", tt.name, err)
		}
	}
}

func TestGitDiffRefusesAnOption(t *testing.T) {
	t.Parallel()
	if _, err := gitDiff("--output=/tmp/x"); err == nil {
		t.Fatal("a base that starts with - was passed to git")
	}
}

// "and more" ends the list once, however many files have more uncovered lines.
func TestTheListEndsOnce(t *testing.T) {
	t.Parallel()
	args := setup(t, 0)
	two := profile + "example.com/m/pkg/b.go:3.10,5.2 1 0\nexample.com/m/pkg/c.go:3.10,5.2 1 0\n"
	if err := os.WriteFile(args[1], []byte(two), 0o600); err != nil {
		t.Fatal(err)
	}
	diff := "+++ b/pkg/a.go\n@@ -0,0 +8,2 @@\n+++ b/pkg/b.go\n@@ -0,0 +4 @@\n+++ b/pkg/c.go\n@@ -0,0 +4 @@\n"
	var out bytes.Buffer
	_ = run(append([]string{"diff"}, args...), &out, diffOf(diff))
	if n := strings.Count(out.String(), "- and more"); n != 1 {
		t.Errorf(`"- and more" is in the report %d times, want 1:%s`, n, out.String())
	}
}
