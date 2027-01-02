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

func TestRun(t *testing.T) {
	t.Parallel()
	const portal = "../../../internal/portal/static"
	if err := run([]string{"-dir", portal}, io.Discard); err != nil {
		t.Errorf("the portal's own sheets failed: %v", err)
	}
	dir := t.TempDir()
	for _, name := range []string{"theme.css", "portal.css"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(":root { --new: #000000; }"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := run([]string{"-dir", dir}, &out); !errors.Is(err, errProblems) || !strings.Contains(out.String(), "--new has no dark value") {
		t.Errorf("a token with no dark value: %v with %q", err, out.String())
	}
	if err := run([]string{"-dir", t.TempDir()}, io.Discard); err == nil || errors.Is(err, errProblems) {
		t.Errorf("a folder with no sheets: %v", err)
	}
	if err := run([]string{"-x"}, io.Discard); err == nil {
		t.Error("an unknown flag passed")
	}
}
