package state_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Altirix/switchboard/internal/state"
)

type limit struct {
	Max int `json:"max"`
}

var limits state.Coll[limit] = "limits"

func open(t *testing.T) (*state.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func TestADocumentSurvivesAReopen(t *testing.T) {
	t.Parallel()
	s, path := open(t)
	if err := s.Update(t.Context(), func(tx *state.Tx) error { return limits.Put(tx, "a", limit{Max: 3}) }); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, found, err := limits.Read(t.Context(), s2, "a")

	if err != nil || !found || got.Max != 3 {
		t.Errorf("after a reopen = %+v, %v, %v", got, found, err)
	}
}

func TestAFailedUpdateChangesNothing(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	boom := errors.New("boom")

	err := s.Update(t.Context(), func(tx *state.Tx) error {
		if err := limits.Put(tx, "a", limit{Max: 1}); err != nil {
			return err
		}
		if _, err := tx.Enqueue(state.Command{Type: "sync", Project: "a"}); err != nil {
			return err
		}
		return boom
	})

	_, found, _ := limits.Read(t.Context(), s, "a")
	cmds, _ := s.WaitOutbox(canceled(t), 0)
	if !errors.Is(err, boom) || found || len(cmds) != 0 {
		t.Errorf("after a failed update: err %v, doc %v, %d commands", err, found, len(cmds))
	}
}

func canceled(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

func TestEachSelectsWholeKeyPartsInOrder(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	err := s.Update(t.Context(), func(tx *state.Tx) error {
		for i, k := range []string{state.Key("p", "b"), state.Key("p", "a"), state.Key("p2", "a"), "q"} {
			if err := limits.Put(tx, k, limit{Max: i}); err != nil {
				return err
			}
		}
		return limits.DeletePrefix(tx, "q")
	})
	if err != nil {
		t.Fatal(err)
	}

	var keys []string
	err = s.View(t.Context(), func(tx *state.Tx) error {
		return limits.Each(tx, "p/", func(k string, _ limit) error { keys = append(keys, k); return nil })
	})
	all, _ := limits.ReadAll(t.Context(), s, "")

	if err != nil || len(keys) != 2 || keys[0] != "p/a" || keys[1] != "p/b" || len(all) != 3 {
		t.Errorf("each p/ = %v, %v; all = %v", keys, err, all)
	}
}

func TestDeleteRemovesOneDocument(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	_ = s.Update(t.Context(), func(tx *state.Tx) error { return limits.Put(tx, "a", limit{}) })

	err := s.Update(t.Context(), func(tx *state.Tx) error { return limits.Delete(tx, "a") })

	if _, found, _ := limits.Read(t.Context(), s, "a"); err != nil || found {
		t.Errorf("delete = %v, still there %v", err, found)
	}
}

func TestADocumentOfAnotherShapeIsAnError(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	var names state.Coll[string] = "limits"
	_ = s.Update(t.Context(), func(tx *state.Tx) error { return limits.Put(tx, "a", limit{Max: 1}) })

	_, _, err := names.Read(t.Context(), s, "a")
	_, errAll := names.ReadAll(t.Context(), s, "")

	if err == nil || errAll == nil {
		t.Errorf("read of another shape = %v, %v", err, errAll)
	}
}

func TestEachStopsAtTheFirstError(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	_ = s.Update(t.Context(), func(tx *state.Tx) error {
		_ = limits.Put(tx, "a", limit{})
		return limits.Put(tx, "b", limit{})
	})
	stop := errors.New("stop")
	n := 0

	err := s.View(t.Context(), func(tx *state.Tx) error {
		return limits.Each(tx, "", func(string, limit) error { n++; return stop })
	})

	if !errors.Is(err, stop) || n != 1 {
		t.Errorf("each = %v after %d calls", err, n)
	}
}

func TestOpenRefusesAFolderThatIsNotThere(t *testing.T) {
	t.Parallel()

	s, err := state.Open(filepath.Join(t.TempDir(), "no", "state.db"))
	if err == nil {
		err = s.View(t.Context(), func(*state.Tx) error { return nil })
	}

	if err == nil {
		t.Error("open in a missing folder worked")
	}
}

func TestOpenRefusesAStoreThatALinkLeadsOutOfItsFolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere.db"), path); err != nil {
		t.Fatal(err)
	}

	if _, err := state.Open(path); err == nil {
		t.Error("open through a link out of the folder worked")
	}
}

func TestAWriteInAViewIsRefused(t *testing.T) {
	t.Parallel()
	s, _ := open(t)

	err := s.View(t.Context(), func(tx *state.Tx) error { return limits.Put(tx, "a", limit{}) })

	if err == nil {
		t.Error("a view wrote")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCountAndAPrefixSelectOnlyItsKeys(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	keys := []string{"p", "p.x", "p/a", "p/é", "p0", "q/a"}
	err := s.Update(t.Context(), func(tx *state.Tx) error {
		for _, k := range keys {
			if err := limits.Put(tx, k, limit{}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for prefix, want := range map[string]int{"p/": 2, "p": 5, "": 6, "r": 0} {
		var n int
		err := s.View(t.Context(), func(tx *state.Tx) (err error) { n, err = limits.Count(tx, prefix); return err })
		all, errAll := limits.ReadAll(t.Context(), s, prefix)
		if err != nil || errAll != nil || n != want || len(all) != want {
			t.Errorf("prefix %q: %d counted, %d read, want %d (%v, %v)", prefix, n, len(all), want, err, errAll)
		}
	}
	if err := s.Update(t.Context(), func(tx *state.Tx) error { return limits.DeletePrefix(tx, "p/") }); err != nil {
		t.Fatal(err)
	}
	if all, _ := limits.ReadAll(t.Context(), s, ""); len(all) != 4 {
		t.Errorf("after the delete of p/ = %v, want 4 documents", all)
	}
}
