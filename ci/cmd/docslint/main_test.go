package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repo writes a small repository with one long sentence, and returns the flags that point at it.
func repo(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"README.md":     "One two three four five six.\n",
		"rules.json":    `{"files": ["README.md"], "maxSentenceWords": 5}`,
		"baseline.json": `{"allowed": []}`,
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"-root", dir, "-config", filepath.Join(dir, "rules.json"), "-baseline", filepath.Join(dir, "baseline.json")}
}

func TestNewFindingFails(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if err := run(repo(t), &out); !errors.Is(err, errFindings) || !strings.Contains(out.String(), "README.md:1: sentence") {
		t.Fatalf("err %v, out:\n%s", err, out.String())
	}
}

func TestBaselineAllowsOldFindingsAndMustShrink(t *testing.T) {
	t.Parallel()
	args := repo(t)
	if err := run(append(args, "-write-baseline"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(args, io.Discard); err != nil {
		t.Fatalf("a finding in the baseline failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(args[1], "README.md"), []byte("Short.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(args, &out); !errors.Is(err, errFindings) || !strings.Contains(out.String(), "fixed, remove it") {
		t.Fatalf("a stale baseline entry passed: %v\n%s", err, out.String())
	}
}

func TestBadUse(t *testing.T) {
	t.Parallel()
	args := repo(t)
	for name, a := range map[string][]string{
		"unknown flag":     {"-x"},
		"missing config":   append(args, "-config", filepath.Join(t.TempDir(), "missing")),
		"missing baseline": append(args, "-baseline", filepath.Join(t.TempDir(), "missing")),
		"missing root":     append(args, "-root", filepath.Join(t.TempDir(), "missing")),
		"bad config":       append(args, "-config", args[1]+"/README.md"),
		"unwritable":       append(args, "-baseline", filepath.Join(t.TempDir(), "missing", "b.json"), "-write-baseline"),
	} {
		if err := run(a, io.Discard); err == nil || errors.Is(err, errFindings) {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
}
