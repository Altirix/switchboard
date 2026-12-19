package kit_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/state"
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

type doc struct {
	Version int `json:"version"`
	N       int `json:"n"`
}

// states gives a States on a new store in a new state folder.
func states(t *testing.T, dir string) *kit.States[doc] {
	t.Helper()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &kit.States[doc]{
		Store: st, Dir: dir, Coll: state.ProjectScope + "doc", File: "doc.json",
		New: func() *doc { return &doc{Version: 1} },
		Check: func(s *doc) error {
			if s.Version != 1 {
				return os.ErrInvalid
			}
			return nil
		},
	}
}

func read(t *testing.T, s *kit.States[doc], project string) (got doc, loaded bool) {
	t.Helper()
	err := s.With(t.Context(), project, func(d *doc, l bool) (bool, error) { got, loaded = *d, l; return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	return got, loaded
}

func TestStatesSavesAChange(t *testing.T) {
	t.Parallel()
	s := states(t, t.TempDir())

	err := s.With(t.Context(), "p", func(d *doc, _ bool) (bool, error) { d.N = 7; return true, nil })

	if got, loaded := read(t, s, "p"); err != nil || got != (doc{Version: 1, N: 7}) || loaded {
		t.Errorf("after the change = %+v, loaded %v, %v", got, loaded, err)
	}
}

func TestStatesSaveNothingWhenTheChangeFails(t *testing.T) {
	t.Parallel()
	s := states(t, t.TempDir())
	boom := errors.New("boom")

	err := s.With(t.Context(), "p", func(d *doc, _ bool) (bool, error) { d.N = 7; return true, boom })

	if got, loaded := read(t, s, "p"); !errors.Is(err, boom) || got.N != 0 || !loaded {
		t.Errorf("after a failed change = %+v, loaded %v, %v", got, loaded, err)
	}
}

func TestStatesMoveAnOldFileInOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "projects", "p", "doc.json")
	writeFile(t, path, `{"version":1,"n":3}`)
	s := states(t, dir)

	got, loaded := read(t, s, "p")

	if _, err := os.Stat(path + ".imported"); got.N != 3 || !loaded || err != nil {
		t.Errorf("imported = %+v, loaded %v, set aside %v", got, loaded, err)
	}
}

func TestStatesRefuseAnOldFileThatIsNotValid(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"version": `{"version":2}`, "unknown key": `{"version":1,"x":1}`, "broken": `{`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "projects", "p", "doc.json"), body)

			err := states(t, dir).With(t.Context(), "p", func(*doc, bool) (bool, error) { return false, nil })

			if err == nil || !strings.Contains(err.Error(), "doc.json") {
				t.Errorf("load = %v; want an error that names the file", err)
			}
		})
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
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
