package nolint_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/ci/nolint"
)

func TestCountAddsTheMarkersOfEachFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{
		"a.go": "x := 1 " + nolint.Marker + ":gosec // why\n" + nolint.Marker + ":errcheck // why\n",
		"b.go": "y := 2 " + nolint.Marker + ":unused // why\n",
		"c.go": "z := 3\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	n, err := nolint.Count(root, []string{"a.go", "b.go", "c.go"})

	if err != nil || n != 3 {
		t.Errorf("Count = %d, %v, want 3, nil", n, err)
	}
}

func TestCountFailsOnAMissingFile(t *testing.T) {
	t.Parallel()

	_, err := nolint.Count(t.TempDir(), []string{"gone.go"})

	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Count = %v, want os.ErrNotExist", err)
	}
}

func TestCheckPassesAtTheMaximum(t *testing.T) {
	t.Parallel()

	err := nolint.Check(5, nolint.Config{Max: 5})
	if err != nil {
		t.Errorf("Check = %v, want nil", err)
	}
}

func TestCheckFailsAboveTheMaximum(t *testing.T) {
	t.Parallel()

	err := nolint.Check(6, nolint.Config{Max: 5})

	if !errors.Is(err, nolint.ErrTooMany) || !strings.Contains(err.Error(), "6") {
		t.Errorf("Check = %v, want ErrTooMany with the count 6", err)
	}
}

func TestCheckFailsBelowTheMaximumAndGivesTheNewOne(t *testing.T) {
	t.Parallel()

	err := nolint.Check(4, nolint.Config{Max: 5})

	if !errors.Is(err, nolint.ErrTooFew) || !strings.Contains(err.Error(), "ci/nolint.json to 4") {
		t.Errorf("Check = %v, want ErrTooFew that says to lower the maximum to 4", err)
	}
}

func TestCountFailsOnAMissingRoot(t *testing.T) {
	t.Parallel()

	_, err := nolint.Count(filepath.Join(t.TempDir(), "gone"), nil)

	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Count = %v, want os.ErrNotExist", err)
	}
}
