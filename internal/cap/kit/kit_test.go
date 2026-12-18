package kit_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/kit"
)

func TestClipCutsWholeCharacters(t *testing.T) {
	t.Parallel()

	got := kit.Clip("ééééé", 3)

	if got != "ééé…" {
		t.Errorf("clip = %q", got)
	}
}

func TestClipKeepsAShortText(t *testing.T) {
	t.Parallel()

	got := kit.Clip("abc", 3)

	if got != "abc" {
		t.Errorf("clip = %q", got)
	}
}

func TestArgsRefusesAnUnknownKey(t *testing.T) {
	t.Parallel()

	_, err := kit.Args[struct {
		Unit string `json:"unit"`
	}](json.RawMessage(`{"unit":"a","units":"b"}`))

	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("args = %v", err)
	}
}

type state struct {
	Version int `json:"version"`
	N       int `json:"n"`
}

func states() *kit.States[state] {
	return &kit.States[state]{
		New: func() *state { return &state{Version: 1} },
		Check: func(s *state) error {
			if s.Version != 1 {
				return os.ErrInvalid
			}
			return nil
		},
	}
}

func TestStatesSavesAChange(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "p", "state.json")

	err := states().With(path, func(s *state, _ bool) (bool, error) { s.N = 7; return true, nil })

	var got state
	if err := states().With(path, func(s *state, _ bool) (bool, error) { got = *s; return false, nil }); err != nil {
		t.Fatal(err)
	}
	if err != nil || got != (state{Version: 1, N: 7}) {
		t.Errorf("after a restart = %+v, %v", got, err)
	}
}

func TestStatesRefusesAFileThatIsNotValid(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"version": `{"version":2}`, "unknown key": `{"version":1,"x":1}`, "broken": `{`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			err := states().With(path, func(*state, bool) (bool, error) { return false, nil })

			if err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("load = %v; want an error that names the file", err)
			}
		})
	}
}

func TestPerDirGivesOneValueForAFolder(t *testing.T) {
	t.Parallel()
	var p kit.PerDir[int]
	dir := t.TempDir()
	made := 0
	create := func(string) *int { made++; return &made }

	a, b := p.Get(dir, create), p.Get(dir+"/", create)

	if a != b || made != 1 {
		t.Errorf("two Gets of one folder gave %p and %p, %d made", a, b, made)
	}
}
