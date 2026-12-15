package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestRun(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "boards"), 0o750); err != nil {
		t.Fatal(err)
	}
	screens := `{"screens": [{"id": "o", "route": "/", "boards": {"desktop": "Overview"}}]}`
	if err := os.WriteFile(filepath.Join(dir, "screens.json"), []byte(screens), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"-dir", dir}, &out); !errors.Is(err, errProblems) {
		t.Fatalf("a board with no picture passed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "boards", "overview.png"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-dir", dir}, io.Discard); err != nil {
		t.Fatalf("a full map failed: %v", err)
	}
	if err := run([]string{"-dir", filepath.Join(t.TempDir(), "missing")}, io.Discard); err == nil || errors.Is(err, errProblems) {
		t.Fatalf("a missing folder: %v", err)
	}
	if err := run([]string{"-x"}, io.Discard); err == nil {
		t.Fatal("an unknown flag passed")
	}
}
