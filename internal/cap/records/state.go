package records

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/state"
)

// State is what the gateway keeps of a project's records: the conflicts of the lead's last merge, and the winners
// that the owner picked in the portal.
type State struct {
	Conflicts []FolderConflicts `json:"conflicts,omitempty"`
	// At and By say when, and by which session, the lead last merged.
	At    time.Time `json:"at,omitzero"`
	By    string    `json:"by,omitempty"`
	Picks []Pick    `json:"picks,omitempty"`
}

// FolderConflicts are the conflicts of one records folder.
type FolderConflicts struct {
	Dir       string             `json:"dir"`
	Conflicts []records.Conflict `json:"conflicts"`
}

// Pick is a record that the owner picked to win its address and kind. The lead's next merge applies it.
type Pick struct {
	ID string    `json:"id"`
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// ErrNoConflict says that a record is in no conflict of the lead's last merge.
var ErrNoConflict = errors.New("no conflict of the last merge holds this record")

// recordStates is the collection of the records state, by project.
const recordStates state.Coll[State] = state.ProjectScope + "records"

// Book keeps the State of each project in the gateway's store. One Book serves a state folder.
type Book struct {
	states kit.States[State]
}

var books kit.PerDir[Book]

// OpenBook gives the Book of a gateway config and its store.
func OpenBook(cfg *gateway.Config, st *state.Store) *Book {
	return books.Get(cfg.StateDir, func(dir string) *Book {
		return &Book{states: kit.States[State]{Store: st, Dir: dir, Coll: recordStates, File: "records.json"}}
	})
}

// State gives a project's state.
func (b *Book) State(ctx context.Context, project string) (State, error) {
	var out State
	err := b.with(ctx, project, func(st *State) bool {
		out = *st
		out.Conflicts, out.Picks = slices.Clone(st.Conflicts), slices.Clone(st.Picks)
		return false
	})
	return out, err
}

// Pick keeps a record to win its address and kind at the lead's next merge.
func (b *Book) Pick(ctx context.Context, project, id, by string, now time.Time) error {
	return b.with(ctx, project, func(st *State) bool {
		if !st.holds(id) {
			return false
		}
		st.Picks = append(slices.DeleteFunc(st.Picks, func(p Pick) bool { return p.ID == id }), Pick{ID: id, By: by, At: now})
		return true
	}, ErrNoConflict)
}

// holds reports whether a conflict holds a record.
func (st *State) holds(id string) bool {
	for _, f := range st.Conflicts {
		for _, c := range f.Conflicts {
			if slices.ContainsFunc(c.Records, func(r records.Record) bool { return r.ID == id }) {
				return true
			}
		}
	}
	return false
}

// with runs f on a project's state under the lock, and saves it when f reports a change. With unchanged, a run that
// changes nothing gives that error.
func (b *Book) with(ctx context.Context, project string, f func(st *State) bool, unchanged ...error) error {
	return b.states.With(ctx, project, func(st *State, _ bool) (bool, error) {
		if f(st) {
			return true, nil
		}
		return false, errors.Join(unchanged...)
	})
}
