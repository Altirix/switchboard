package state_test

import (
	"errors"
	"testing"

	"github.com/Altirix/switchboard/internal/state"
)

func TestTheOutboxGivesCommandsInOrderUntilAcknowledged(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	var first int64
	err := s.Update(t.Context(), func(tx *state.Tx) error {
		var err error
		if first, err = tx.Enqueue(state.Command{Type: "sync", Project: "a"}); err != nil {
			return err
		}
		_, err = tx.Enqueue(state.Command{Type: "push", Project: "a", Branch: "agent/x"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	var was, again bool
	err = s.Update(t.Context(), func(tx *state.Tx) error {
		var err error
		if was, err = tx.Ack(first); err != nil {
			return err
		}
		again, err = tx.Ack(first)
		return err
	})
	cmds, werr := s.WaitOutbox(t.Context(), 0)

	if err != nil || werr != nil || !was || again {
		t.Fatalf("ack = %v %v (%v, %v)", was, again, err, werr)
	}
	if len(cmds) != 1 || cmds[0].Type != "push" || cmds[0].Branch != "agent/x" || cmds[0].ID <= first {
		t.Errorf("outbox = %+v", cmds)
	}
}

func TestWaitOutboxWakesAtTheNextCommand(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	got := make(chan []state.Command)
	go func() {
		cmds, _ := s.WaitOutbox(t.Context(), 0)
		got <- cmds
	}()

	// The reader may start before or after the write. Either way it gives the command.
	err := s.Update(t.Context(), func(tx *state.Tx) error {
		_, err := tx.Enqueue(state.Command{Type: "sync", Project: "a"})
		return err
	})

	if cmds := <-got; err != nil || len(cmds) != 1 {
		t.Errorf("wait = %+v, %v", cmds, err)
	}
}

func TestWaitOutboxGivesNothingWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	s, _ := open(t)

	cmds, err := s.WaitOutbox(canceled(t), 0)

	if err != nil || len(cmds) != 0 {
		t.Errorf("wait = %+v, %v", cmds, err)
	}
}

func TestAnIDsAreNotReusedAfterAnAck(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	enqueue := func() int64 {
		var id int64
		_ = s.Update(t.Context(), func(tx *state.Tx) error {
			var err error
			id, err = tx.Enqueue(state.Command{Type: "sync", Project: "a"})
			return err
		})
		return id
	}
	a := enqueue()
	_ = s.Update(t.Context(), func(tx *state.Tx) error { _, err := tx.Ack(a); return err })

	if b := enqueue(); b <= a {
		t.Errorf("id after an ack = %d, before %d", b, a)
	}
}

func TestDropProjectRemovesOneProjectsStateAndCommands(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	var claims state.Coll[string] = state.ProjectScope + "claims"
	err := s.Update(t.Context(), func(tx *state.Tx) error {
		for _, p := range []string{"a", "b", "a"} {
			if _, err := tx.Enqueue(state.Command{Type: "sync", Project: p}); err != nil {
				return err
			}
		}
		return errors.Join(claims.Put(tx, "a", "x"), claims.Put(tx, "a/main", "x"), claims.Put(tx, "ab", "x"),
			claims.Put(tx, "b", "x"), limits.Put(tx, "a", limit{}))
	})
	must(t, err)

	must(t, s.Update(t.Context(), func(tx *state.Tx) error { return tx.DropProject("a") }))

	cmds, werr := s.WaitOutbox(t.Context(), 0)
	left, _ := claims.ReadAll(t.Context(), s, "")
	_, other, _ := limits.Read(t.Context(), s, "a")
	if werr != nil || len(cmds) != 1 || cmds[0].Project != "b" {
		t.Errorf("outbox = %+v, %v", cmds, werr)
	}
	if len(left) != 2 || left["ab"] == "" || left["b"] == "" || !other {
		t.Errorf("left = %v; a collection outside the scope kept = %v", left, other)
	}
}
