package cliutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestJSONFiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "a.json")
	if err := WriteJSON(path, map[string]int{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "{\n  \"a\": 1\n}\n" { //nolint:gosec // The test made the path.
		t.Fatalf("file = %q, %v", b, err)
	}
	var v map[string]int
	if err := ReadJSON(path, &v); err != nil || v["a"] != 1 {
		t.Fatalf("ReadJSON = %v, %v", v, err)
	}
	if err := ReadJSON(path, &[]int{}); err == nil {
		t.Error("a JSON of the wrong shape gave no error")
	}
	if err := ReadJSON(filepath.Join(t.TempDir(), "none"), &v); err == nil {
		t.Error("a missing file gave no error")
	}
	if err := WriteJSON(path, func() {}); err == nil {
		t.Error("a value that is not JSON gave no error")
	}
}
