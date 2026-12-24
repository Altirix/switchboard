package shared

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Altirix/switchboard/internal/cap/kit"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/state"
)

// Change is a change request (docs/design.md, section 9.5).
type Change struct {
	ID     string `json:"id"`
	Target string `json:"target"`
	// From is the session that asked, with its branch and client.
	From   string `json:"from"`
	Branch string `json:"branch,omitempty"`
	Client string `json:"client,omitempty"`
	Text   string `json:"text"`
	Patch  string `json:"patch,omitempty"`
	// Status is open, accepted, rejected or superseded.
	Status     string    `json:"status"`
	Note       string    `json:"note,omitempty"`
	Created    time.Time `json:"created"`
	Resolved   time.Time `json:"resolved,omitzero"`
	ResolvedBy string    `json:"resolvedBy,omitempty"`
}

// The statuses of a change.
const (
	StatusOpen       = "open"
	StatusAccepted   = "accepted"
	StatusRejected   = "rejected"
	StatusSuperseded = "superseded"
)

// Version is the latest published version of a shared unit.
type Version struct {
	Number int       `json:"number"`
	Branch string    `json:"branch"`
	Commit string    `json:"commit"`
	Time   time.Time `json:"time"`
	// Files maps each file of the unit to its object id at Commit.
	Files map[string]string `json:"files"`
	// Gone lists files that an earlier version or the base branch had, and this one does not.
	Gone []string `json:"gone,omitempty"`
	// Branches lists the branches that took this version with sync_shared. Such a branch may publish the next one.
	Branches []string `json:"branches,omitempty"`
}

// follows reports whether a branch may publish the version after v: it made v, took it with sync_shared, or its
// commit descends from v's.
func (v *Version) follows(branch string, descends map[string]string, unit string) bool {
	return v.Branch == branch || slices.Contains(v.Branches, branch) || descends[unit] == v.Commit
}

// Stale says that a unit needs a newer version of a shared unit.
type Stale struct {
	Shared string `json:"shared"`
	From   int    `json:"from"`
	To     int    `json:"to"`
}

// State is the shared state of one project, in projects/<p>/shared.json.
type State struct {
	Format  int                 `json:"format"`
	Next    int                 `json:"next"`
	Changes []Change            `json:"changes,omitempty"`
	Units   map[string]*Version `json:"units,omitempty"`
	Stale   map[string][]Stale  `json:"stale,omitempty"`
}

// mark sets a stale mark on unit for a new version of shared. An older mark for the same shared unit keeps its From.
func (st *State) mark(unit, shared string, from, to int) {
	if st.Stale == nil {
		st.Stale = map[string][]Stale{}
	}
	for i, m := range st.Stale[unit] {
		if m.Shared == shared {
			st.Stale[unit][i].To = to
			return
		}
	}
	st.Stale[unit] = append(st.Stale[unit], Stale{Shared: shared, From: from, To: to})
}

// clear drops the stale mark of unit for shared. It reports whether there was one.
func (st *State) clear(unit, shared string) bool {
	marks := st.Stale[unit]
	for i, m := range marks {
		if m.Shared == shared {
			st.Stale[unit] = append(marks[:i:i], marks[i+1:]...)
			if len(st.Stale[unit]) == 0 {
				delete(st.Stale, unit)
			}
			return true
		}
	}
	return false
}

// took notes that a branch took a version of shared: the units that its session holds are no longer stale. It reports
// whether the state changed. A version that is no longer the latest one changes nothing: the units need the next one.
func (st *State) took(held []string, shared string, number int, branch string) bool {
	cur := st.Units[shared]
	if cur == nil || cur.Number != number {
		return false
	}
	changed := false
	for _, unit := range held {
		changed = st.clear(unit, shared) || changed
	}
	if !slices.Contains(cur.Branches, branch) {
		cur.Branches, changed = append(cur.Branches, branch), true
	}
	return changed
}

// sharedStates is the collection of the shared state, by project.
const sharedStates state.Coll[State] = state.ProjectScope + "shared"

// store keeps the shared state of every project of a gateway.
type store struct {
	states kit.States[State]
	units  *unitscap.Manager
}

// newStore makes the store of a gateway config, its store and its units manager. The Book holds it, and every kind
// of a gateway shares the Book.
func newStore(cfg *gateway.Config, st *state.Store, m *unitscap.Manager) *store {
	return &store{units: m, states: kit.States[State]{
		Store: st, Dir: cfg.StateDir, Coll: sharedStates, File: "shared.json",
		New: func() *State { return &State{Format: 1, Next: 1} },
		Check: func(st *State) error {
			if st.Format != 1 {
				return fmt.Errorf("format %d is not known", st.Format)
			}
			return nil
		},
	}}
}

// with runs f on a project's state in one transaction. When f reports a change, with saves the state. When f fails,
// nothing is saved.
func (s *store) with(ctx context.Context, project string, f func(st *State) (bool, error)) error {
	return s.states.With(ctx, project, f)
}

// withClaims runs f on a project's state and its claim table in one transaction, so that a change can check a holder
// that cannot change meanwhile. When f reports a change, withClaims saves the state.
func (s *store) withClaims(ctx context.Context, project string, f func(st *State, t *unitscap.Table) (bool, error)) error {
	if err := s.units.Prepare(ctx, project); err != nil {
		return err
	}
	if err := s.states.Prepare(ctx, project); err != nil {
		return err
	}
	return s.states.Store.Update(ctx, func(tx *state.Tx) error {
		t, err := s.units.TableIn(tx, project)
		if err != nil {
			return err
		}
		return s.states.In(tx, project, func(st *State) (bool, error) { return f(st, t) })
	})
}

// read runs f on a project's state, for a caller that does not change it.
func (s *store) read(ctx context.Context, project string, f func(st *State)) error {
	return s.with(ctx, project, func(st *State) (bool, error) {
		f(st)
		return false, nil
	})
}
