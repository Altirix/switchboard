package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/ci/nolint"
	"github.com/Altirix/switchboard/internal/gittest"
)

// repo makes a repository that tracks a.go, with two suppressions, and has an untracked b.go, with one. It writes a
// config with limit as the maximum, and returns the flags that point at both.
func repo(t *testing.T, limit string) []string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"a.go":        "x := 1 " + nolint.Marker + ":gosec // why\n" + nolint.Marker + ":errcheck // why\n",
		"b.go":        "y := 2 " + nolint.Marker + ":unused // why\n",
		"nolint.json": `{"max": ` + limit + `}`,
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, dir, "init", "--quiet")
	gittest.Run(t, dir, "add", "a.go")
	return []string{"-root", dir, "-config", filepath.Join(dir, "nolint.json")}
}

func TestTheTrackedCountAtTheMaximumPasses(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer

	err := run(t.Context(), repo(t, "2"), &out)

	if err != nil || !strings.Contains(out.String(), "2 lint suppressions") {
		t.Errorf("run = %v, out:\n%s", err, out.String())
	}
}

func TestACountAboveTheMaximumFails(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer

	err := run(t.Context(), repo(t, "1"), &out)

	if !errors.Is(err, errFailed) || !strings.Contains(out.String(), "remove the new suppressions") {
		t.Errorf("run = %v, out:\n%s", err, out.String())
	}
}

func TestACountBelowTheMaximumFailsUntilTheMaximumComesDown(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer

	err := run(t.Context(), repo(t, "3"), &out)

	if !errors.Is(err, errFailed) || !strings.Contains(out.String(), "ci/nolint.json to 2") {
		t.Errorf("run = %v, out:\n%s", err, out.String())
	}
}

func TestBadUse(t *testing.T) {
	t.Parallel()
	args := repo(t, "2")
	for name, a := range map[string][]string{
		"unknown flag":   {"-x"},
		"missing config": {"-config", filepath.Join(t.TempDir(), "none.json")},
		"not a repo":     {"-root", t.TempDir(), "-config", args[3]},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := run(t.Context(), a, io.Discard)

			if err == nil || errors.Is(err, errFailed) {
				t.Errorf("run = %v, want a usage error", err)
			}
		})
	}
}
