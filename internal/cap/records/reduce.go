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
		if err := c.pick(s, a.Pick); err != nil {
			return "", err
		}
	}
	results, err := c.reduceAll(ctx, s)
	if err != nil {
		return "", err
	}
	return summary(results), nil
}

// reduceAll merges each records folder of the session's work tree, and writes the merged file and the conflicts.
func (c *Capability) reduceAll(ctx context.Context, s *gateway.Session) ([]folderResult, error) {
	unitList, err := c.units.Units(ctx, s.Project())
	if err != nil {
		return nil, err
	}
	owner := func(addr string) string {
		if n, err := units.ParseAddr(addr); err == nil {
			if u, ok := units.RangeOwner(unitList, n); ok {
				return u.ID
			}
		}
		return ""
	}
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []folderResult
	for _, dir := range c.folders(root, false) {
		list, err := read(root, dir)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			continue
		}
		merged, conflicts := records.Reduce(list, owner)
		if err := errors.Join(
			root.WriteFile(dir+MergedFile, records.Lines(merged), 0o660),
			root.WriteFile(dir+ConflictsFile, records.Markdown(conflicts), 0o660),
		); err != nil {
			return nil, err
		}
		out = append(out, folderResult{dir: dir, n: len(list), merged: merged, conflicts: conflicts})
	}
	return out, nil
}

// read gives the records of every session's file in a folder. The reducer's own file and the rejected records are
// left out.
func read(root *os.Root, dir string) ([]records.Record, error) {
	entries, err := fs.ReadDir(root.FS(), cleanDir(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []records.Record
	for _, e := range entries {
		n := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(n, ".jsonl") || n == MergedFile || strings.HasPrefix(n, rejectedFile) {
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
		out = append(out, list...)
	}
	return out, nil
}

// pick adds the lead's record that makes a record win its address and kind, in the record's folder.
func (c *Capability) pick(s *gateway.Session, id string) error {
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return err
	}
	var found *records.Record
	dir := ""
	for _, d := range c.folders(root, false) {
		list, err := read(root, d)
		if err != nil {
			_ = root.Close()
			return err
		}
		if i := slices.IndexFunc(list, func(r records.Record) bool { return r.ID == id }); i >= 0 {
			found, dir = &list[i], d
			break
		}
	}
	_ = root.Close()
	if found == nil {
		return fmt.Errorf("no record has the id %q", id)
	}
	r := records.Record{
		Addr: found.Addr, Kind: found.Kind, Value: found.Value, Why: "the lead picked " + id,
		Session: s.ID(), TS: c.Now().UTC(), Supersedes: id, Lead: true,
	}
	return c.add(s, dir+s.ID()+".jsonl", r)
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
