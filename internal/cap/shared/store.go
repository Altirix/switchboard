package shared

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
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

// store keeps the shared state of every project of a gateway, one lock for all.
type store struct {
	dir    string
	mu     sync.Mutex
	states map[string]*State
}

var (
	openMu sync.Mutex
	opened = map[string]*store{}
)

// open gives the store of a state folder. Every kind of a gateway shares it.
func open(stateDir string) *store {
	openMu.Lock()
	defer openMu.Unlock()
	root := filepath.Clean(stateDir)
	if s, ok := opened[root]; ok {
		return s
	}
	s := &store{dir: root, states: map[string]*State{}}
	opened[root] = s
	return s
}

func (s *store) path(project string) string {
	return filepath.Join(s.dir, "projects", project, "shared.json")
}

// with runs f on a project's state under the lock. When f reports a change, with saves the state.
func (s *store) with(project string, f func(st *State) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[project]
	if !ok {
		loaded, err := s.load(project)
		if err != nil {
			return err
		}
		st = loaded
		s.states[project] = st
	}
	changed, err := f(st)
	if !changed {
		return err
	}
	b, merr := json.MarshalIndent(st, "", "  ")
	if merr != nil {
		return errors.Join(err, merr)
	}
	return errors.Join(err, gateway.WriteFileAtomic(s.path(project), append(b, '\n')))
}

// read runs f on a project's state under the lock, for a caller that does not change it.
func (s *store) read(project string, f func(st *State)) error {
	return s.with(project, func(st *State) (bool, error) {
		f(st)
		return false, nil
	})
}

func (s *store) load(project string) (*State, error) {
	b, err := os.ReadFile(s.path(project))
	if errors.Is(err, fs.ErrNotExist) {
		return &State{Format: 1, Next: 1}, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&st); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path(project), err)
	}
	if st.Format != 1 {
		return nil, fmt.Errorf("%s: format %d is not known", s.path(project), st.Format)
	}
	return &st, nil
}
