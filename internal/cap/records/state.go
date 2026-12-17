package records

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/reduce/records"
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

// Book keeps the State of each project, in <stateDir>/projects/<p>/records.json. One Book serves a state folder.
type Book struct {
	dir string
	mu  sync.Mutex
}

var (
	booksMu sync.Mutex
	books   = map[string]*Book{}
)

// OpenBook gives the Book of a gateway config.
func OpenBook(cfg *gateway.Config) *Book {
	booksMu.Lock()
	defer booksMu.Unlock()
	dir := filepath.Clean(cfg.StateDir)
	if b, ok := books[dir]; ok {
		return b
	}
	b := &Book{dir: dir}
	books[dir] = b
	return b
}

func (b *Book) path(project string) string {
	return filepath.Join(b.dir, "projects", project, "records.json")
}

// State gives a project's state.
func (b *Book) State(project string) (State, error) {
	var out State
	err := b.with(project, func(st *State) bool { out = *st; return false })
	return out, err
}

// Pick keeps a record to win its address and kind at the lead's next merge.
func (b *Book) Pick(project, id, by string, now time.Time) error {
	return b.with(project, func(st *State) bool {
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
func (b *Book) with(project string, f func(st *State) bool, unchanged ...error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var st State
	switch raw, err := os.ReadFile(b.path(project)); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&st); err != nil {
			return fmt.Errorf("%s: %w", b.path(project), err)
		}
	}
	if !f(&st) {
		if len(unchanged) > 0 {
			return unchanged[0]
		}
		return nil
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(b.path(project)), 0o750); err != nil {
		return err
	}
	return gateway.WriteFileAtomic(b.path(project), append(raw, '\n'))
}
