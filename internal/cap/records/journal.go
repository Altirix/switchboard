package records

import (
	"context"
	"strconv"
	"strings"

	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/state"
)

// journalEntry is a record as the gateway wrote it. The gateway is the author of records: the lines in the work tree
// only say which records a branch has. The agent can change those files, so the reducer takes each record from the
// journal, and leaves out a line that the journal does not have (docs/design.md, section 9.2).
type journalEntry struct {
	records.Record
	// Rejected is true for a record outside the session's claim. The reducer leaves it out, in any file.
	Rejected bool `json:"rejected,omitempty"`
}

// journal holds the records of each project, by project and record id.
const journal state.Coll[journalEntry] = state.ProjectScope + "record-journal"

// journalKey is the key of a record: the project, a slash, and the record's id.
func journalKey(project, id string) string { return project + "/" + id }

// write gives a record the session's next number and puts it in the journal. It gives the record with its id.
func (b *Book) write(ctx context.Context, project string, r records.Record, rejected bool) (records.Record, error) {
	err := b.states.Store.Update(ctx, func(tx *state.Tx) error {
		n := 0
		err := journal.Each(tx, journalKey(project, r.Session)+"/", func(string, journalEntry) error { n++; return nil })
		if err != nil {
			return err
		}
		r.ID = r.Session + "/" + strconv.Itoa(n+1)
		return journal.Put(tx, journalKey(project, r.ID), journalEntry{Record: r, Rejected: rejected})
	})
	return r, err
}

// journalOf gives the records of a project that the reducer may use, by id.
func (b *Book) journalOf(ctx context.Context, project string) (map[string]records.Record, error) {
	all, err := journal.ReadAll(ctx, b.states.Store, project+"/")
	if err != nil {
		return nil, err
	}
	out := make(map[string]records.Record, len(all))
	for key, e := range all {
		if !e.Rejected {
			out[strings.TrimPrefix(key, project+"/")] = e.Record
		}
	}
	return out, nil
}
