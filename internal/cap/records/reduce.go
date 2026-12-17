package records

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/units"
)

// Tools gives reduce_records.
func (c *Capability) Tools() []gateway.Tool {
	return []gateway.Tool{{
		Definition: json.RawMessage(`{"name":"reduce_records","description":"Only for the lead: merge the records of all sessions in your work tree into ` + MergedFile + `, and list conflicts in ` + ConflictsFile + `. Each records folder is merged on its own. Merge the workers' branches into yours first, then save to commit the result.","inputSchema":{"type":"object","properties":{"pick":{"type":"string","description":"The id of a record from the conflicts, which wins its address and kind."}}}}`),
		Call:       c.reduce,
	}}
}

// folderResult is what the reducer made of one folder.
type folderResult struct {
	dir       string
	n         int
	merged    []records.Record
	conflicts []records.Conflict
}

// reduce runs reduce_records.
func (c *Capability) reduce(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	var a struct {
		Pick string `json:"pick"`
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		return "", fmt.Errorf("arguments: %w", err)
	}
	if l, err := c.units.LeadOf(s.Project().Name); err != nil || l == nil || l.Session != s.ID() {
		return "", errors.Join(err, errors.New("only the lead may merge records. The owner names the lead in the portal"))
	}
	if a.Pick != "" {
		if found, err := c.pick(s, a.Pick); err != nil || !found {
			return "", errors.Join(err, fmt.Errorf("no record has the id %q", a.Pick))
		}
	}
	results, err := c.reduceAll(ctx, s, true)
	if err != nil {
		return "", err
	}
	return summary(results), nil
}

// reduceAll merges each records folder of the session's work tree. With write, it first applies the owner's picks.
// It then writes the merged file and the conflicts, and keeps the conflicts in the state.
func (c *Capability) reduceAll(ctx context.Context, s *gateway.Session, write bool) ([]folderResult, error) {
	if write {
		if err := c.applyPicks(s); err != nil {
			return nil, err
		}
	}
	unitList, err := c.units.Units(ctx, s.Project())
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []folderResult
	for _, dir := range c.folders(root, false) {
		f, err := reduceFolder(root, dir, ownerOf(unitList), write)
		if err != nil {
			return nil, err
		}
		if f.n > 0 {
			out = append(out, f)
		}
	}
	if !write {
		return out, nil
	}
	return out, c.keep(s, out)
}

// ownerOf gives the unit that owns an address now.
func ownerOf(list []units.Unit) records.Owner {
	return func(addr string) string {
		if n, err := units.ParseAddr(addr); err == nil {
			if u, ok := units.RangeOwner(list, n); ok {
				return u.ID
			}
		}
		return ""
	}
}

// reduceFolder merges one folder. With write, it writes the merged file and the conflicts.
func reduceFolder(root *os.Root, dir string, owner records.Owner, write bool) (folderResult, error) {
	list, err := read(root, dir)
	if err != nil || len(list) == 0 {
		return folderResult{}, err
	}
	merged, conflicts := records.Reduce(list, owner)
	if write {
		if err := errors.Join(
			root.WriteFile(dir+MergedFile, records.Lines(merged), 0o660),
			root.WriteFile(dir+ConflictsFile, records.Markdown(conflicts), 0o660),
		); err != nil {
			return folderResult{}, err
		}
	}
	return folderResult{dir: dir, n: len(list), merged: merged, conflicts: conflicts}, nil
}

// keep puts the conflicts of the lead's merge in the state.
func (c *Capability) keep(s *gateway.Session, out []folderResult) error {
	return c.book.with(s.Project().Name, func(st *State) bool {
		st.Conflicts, st.At, st.By = nil, c.Now().UTC(), s.ID()
		for _, f := range out {
			if len(f.conflicts) > 0 {
				st.Conflicts = append(st.Conflicts, FolderConflicts{Dir: f.dir, Conflicts: f.conflicts})
			}
		}
		return true
	})
}

// applyPicks adds a lead record for each pick of the owner whose record is in the work tree, and drops those picks.
func (c *Capability) applyPicks(s *gateway.Session) error {
	st, err := c.book.State(s.Project().Name)
	if err != nil || len(st.Picks) == 0 {
		return err
	}
	var done []string
	for _, p := range st.Picks {
		found, err := c.pick(s, p.ID)
		if err != nil {
			return err
		}
		if found {
			done = append(done, p.ID)
		}
	}
	return c.book.with(s.Project().Name, func(st *State) bool {
		st.Picks = slices.DeleteFunc(st.Picks, func(p Pick) bool { return slices.Contains(done, p.ID) })
		return len(done) > 0
	})
}

// submitted runs the reducer when a unit is submitted (docs/design.md, section 9.2). For the lead, it writes the
// merged files before the save. For a worker, it writes nothing, and tells the agent of conflicts with its records.
// A conflict does not fail the submit: the lead resolves it.
func (c *Capability) submitted(ctx context.Context, s *gateway.Session, _ units.Unit) error {
	l, err := c.units.LeadOf(s.Project().Name)
	if err != nil {
		return err
	}
	lead := l != nil && l.Session == s.ID()
	results, err := c.reduceAll(ctx, s, lead)
	if err != nil {
		return err
	}
	if lead {
		if len(results) > 0 {
			s.Notify("the records were merged before the save. " + summary(results))
		}
		return nil
	}
	var mine []string
	for _, f := range results {
		for _, cf := range f.conflicts {
			if slices.ContainsFunc(cf.Records, func(r records.Record) bool { return r.Session == s.ID() }) {
				mine = append(mine, f.dir+" "+cf.Addr+" "+cf.Kind)
			}
		}
	}
	if len(mine) > 0 {
		s.Notify(fmt.Sprintf("your records conflict with others at %s. The lead or the owner picks the winner after the review.",
			strings.Join(mine[:min(len(mine), maxListed)], "; ")))
	}
	return nil
}

// read gives the records of every session's file in a folder, and of the merged file, so records of a file that a
// branch no longer holds stay. A record that two files hold counts once. The rejected records are left out.
func read(root *os.Root, dir string) ([]records.Record, error) {
	entries, err := fs.ReadDir(root.FS(), cleanDir(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []records.Record
	seen := map[string]bool{}
	for _, e := range entries {
		n := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(n, ".jsonl") || strings.HasPrefix(n, rejectedFile) {
			continue
		}
		if info, err := e.Info(); err != nil || info.Size() > maxFile {
			return nil, fmt.Errorf("%s%s is larger than %d bytes", dir, n, maxFile)
		}
		b, err := root.ReadFile(dir + n)
		if err != nil {
			return nil, err
		}
		list, err := records.Parse(path.Join(dir, n), b)
		if err != nil {
			return nil, err
		}
		for _, r := range list {
			if !seen[r.ID] {
				seen[r.ID] = true
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// pick adds the lead's record that makes a record win its address and kind, in the record's folder. found is false
// when no folder of the work tree holds the record.
func (c *Capability) pick(s *gateway.Session, id string) (found bool, err error) {
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return false, err
	}
	var p *records.Record
	dir := ""
	for _, d := range c.folders(root, false) {
		list, err := read(root, d)
		if err != nil {
			_ = root.Close()
			return false, err
		}
		if i := slices.IndexFunc(list, func(r records.Record) bool { return r.ID == id }); i >= 0 {
			p, dir = &list[i], d
			break
		}
	}
	_ = root.Close()
	if p == nil {
		return false, nil
	}
	r := records.Record{
		Addr: p.Addr, Kind: p.Kind, Value: p.Value, Why: "the lead picked " + id,
		Session: s.ID(), TS: c.Now().UTC(), Supersedes: id, Lead: true,
	}
	return true, c.add(s, dir+s.ID()+".jsonl", r)
}

// summary tells the lead what reduce_records wrote.
func summary(results []folderResult) string {
	if len(results) == 0 {
		return "No records to merge."
	}
	var b strings.Builder
	listed := 0
	for _, f := range results {
		fmt.Fprintf(&b, "Merged %d records into %d in %s%s. %d conflicts are in %s%s.\n",
			f.n, len(f.merged), f.dir, MergedFile, len(f.conflicts), f.dir, ConflictsFile)
		for _, cf := range f.conflicts {
			if listed == maxListed {
				break
			}
			listed++
			ids := make([]string, 0, len(cf.Records))
			for _, r := range cf.Records {
				ids = append(ids, r.ID)
			}
			fmt.Fprintf(&b, "%s %s: records %s. Pick one with reduce_records and pick.\n", cf.Addr, cf.Kind, strings.Join(ids, ", "))
		}
	}
	if total := countConflicts(results); total > listed {
		fmt.Fprintf(&b, "%d more conflicts are in the files.\n", total-listed)
	}
	b.WriteString("Save to commit them.")
	return b.String()
}

func countConflicts(results []folderResult) int {
	n := 0
	for _, f := range results {
		n += len(f.conflicts)
	}
	return n
}
