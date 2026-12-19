package state_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Altirix/switchboard/internal/state"
)

func TestImportMovesAFileInOnce(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "limits.json")
	if err := os.WriteFile(path, []byte(`{"max":4}`), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(tx *state.Tx, b []byte) error {
		var l limit
		if err := json.Unmarshal(b, &l); err != nil {
			return err
		}
		return limits.Put(tx, "a", l)
	}

	err := s.Import(t.Context(), dir, "limits.json", load)
	again := s.Import(t.Context(), dir, "limits.json", func(*state.Tx, []byte) error { return errors.New("read twice") })

	got, _, _ := limits.Read(t.Context(), s, "a")
	if _, serr := os.Stat(path + ".imported"); err != nil || again != nil || got.Max != 4 || serr != nil {
		t.Errorf("import = %v, again %v, got %+v, renamed %v", err, again, got, serr)
	}
}

func TestAFailedImportKeepsTheFileAndWritesNothing(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "limits.json")
	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}

	err := s.Import(t.Context(), dir, "limits.json", func(tx *state.Tx, b []byte) error {
		_ = limits.Put(tx, "a", limit{})
		var l limit
		return json.Unmarshal(b, &l)
	})

	_, found, _ := limits.Read(t.Context(), s, "a")
	if _, serr := os.Stat(path); err == nil || found || serr != nil {
		t.Errorf("import = %v, wrote %v, file kept %v", err, found, serr)
	}
}

func TestImportOfAFolderFails(t *testing.T) {
	t.Parallel()
	s, _ := open(t)

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "limits.json"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := s.Import(t.Context(), dir, "limits.json", func(*state.Tx, []byte) error { return nil }); err == nil {
		t.Error("import of a folder worked")
	}
}

func TestImportOfAMissingFolderIsNothing(t *testing.T) {
	t.Parallel()
	s, _ := open(t)

	if err := s.Import(t.Context(), filepath.Join(t.TempDir(), "gone"), "x.json", nil); err != nil {
		t.Errorf("import = %v", err)
	}
}
