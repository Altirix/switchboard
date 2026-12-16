// Package records is the records capability (docs/design.md, sections 9.2 and 14d). It turns a server's tool calls
// into records in the work tree, keeps records outside the session's claim apart, and lets the lead merge them with
// the generic records reducer.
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
	"sync"
	"time"

	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/units"
)

// Name is the capability's name.
const Name = "records"

// The files that the reducer writes in the records folder. Only the lead's branch may push them.
const (
	MergedFile    = "merged.jsonl"
	ConflictsFile = "conflicts.md"
	rejectedFile  = "rejected-"
	maxFile       = 16 << 20
	maxListed     = 20
)

// Capability is the records capability of one kind.
type Capability struct {
	cfg   gateway.RecordsConfig
	units *unitscap.Manager
	// mu orders the appends to the files, so two records never get one number.
	mu sync.Mutex
	// Now is the clock. Tests change it.
	Now func() time.Time
}

// New makes the capability for a kind.
func New(env gateway.CapabilityEnv) (gateway.Capability, error) {
	if env.Kind.Records == nil {
		return nil, errors.New("the records capability needs records.tools")
	}
	return &Capability{cfg: *env.Kind.Records, units: unitscap.Open(env.Config), Now: time.Now}, nil
}

// Name gives the capability's name.
func (c *Capability) Name() string { return Name }

// Called writes a record for a call of a mapped tool. A record outside the session's claim goes to
// rejected-<session>.jsonl, and the agent gets a notice (docs/design.md, section 9.2).
func (c *Capability) Called(ctx context.Context, s *gateway.Session, tool string, args json.RawMessage) {
	i := slices.IndexFunc(c.cfg.Tools, func(t gateway.RecordTool) bool { return t.Tool == tool })
	if i < 0 {
		return
	}
	t := c.cfg.Tools[i]
	addrs, values := unitscap.Arguments(args, t.Addr), unitscap.Arguments(args, t.Value)
	if len(addrs) != 1 || len(values) != 1 {
		return
	}
	a, err := units.ParseAddr(addrs[0])
	if err != nil {
		return
	}
	r := records.Record{Addr: fmt.Sprintf("%#x", a), Kind: t.Record, Value: values[0], Session: s.ID(), TS: c.Now().UTC()}
	if t.Why != "" {
		if why := unitscap.Arguments(args, t.Why); len(why) == 1 {
			r.Why = why[0]
		}
	}
	unit, owned, lead, err := c.owner(ctx, s, a)
	if err != nil {
		s.Log().Error("cannot check the claim of a record", "error", err.Error())
		return
	}
	r.Unit, r.Lead = unit, lead
	file := s.ID() + ".jsonl"
	if !owned {
		file = rejectedFile + file
	}
	if err := c.add(s, file, r); err != nil {
		s.Log().Error("cannot write a record", "error", err.Error())
		return
	}
	if !owned {
		s.Notify(fmt.Sprintf("the %s record at %s is outside your claim, so it went to %s%s. Claim the unit that owns the address first: call list_units.",
			r.Kind, r.Addr, c.cfg.Dir, file))
	}
}

// owner gives the unit that owns an address, and whether the session may write a record there: it holds that unit,
// or no unit owns the address and the session holds any unit. The lead may write anywhere.
func (c *Capability) owner(ctx context.Context, s *gateway.Session, a uint64) (unit string, owned, lead bool, err error) {
	list, err := c.units.Units(ctx, s.Project())
	if err != nil {
		return "", false, false, err
	}
	claims, err := c.units.Claims(s.Project().Name)
	if err != nil {
		return "", false, false, err
	}
	l, err := c.units.LeadOf(s.Project().Name)
	if err != nil {
		return "", false, false, err
	}
	lead = l != nil && l.Session == s.ID()
	held := slices.ContainsFunc(claims, func(cl unitscap.Claim) bool { return cl.Session == s.ID() && cl.Parked.IsZero() })
	if u, ok := units.RangeOwner(list, a); ok {
		mine := slices.ContainsFunc(claims, func(cl unitscap.Claim) bool { return cl.Unit == u.ID && cl.Session == s.ID() && cl.Parked.IsZero() })
		return u.ID, mine || lead, lead, nil
	}
	return "", held || lead, lead, nil
}

// add appends a record to a file of the records folder, and gives it the next id of the file.
func (c *Capability) add(s *gateway.Session, file string, r records.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return err
	}
	defer root.Close()
	name := c.cfg.Dir + file
	old, err := root.ReadFile(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	r.ID = fmt.Sprintf("%s/%d", strings.TrimSuffix(file, ".jsonl"), 1+strings.Count(string(old), "\n"))
	if err := root.MkdirAll(strings.TrimSuffix(c.cfg.Dir, "/"), 0o770); err != nil {
		return err
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o660)
	if err != nil {
		return err
	}
	_, err = f.Write(records.Lines([]records.Record{r}))
	return errors.Join(err, f.Close())
}

// Tools gives reduce_records.
func (c *Capability) Tools() []gateway.Tool {
	return []gateway.Tool{{
		Definition: json.RawMessage(`{"name":"reduce_records","description":"Only for the lead: merge the records of all sessions in your work tree into ` + MergedFile + `, and list conflicts in ` + ConflictsFile + `. Merge the workers' branches into yours first, then save to commit the result.","inputSchema":{"type":"object","properties":{"pick":{"type":"string","description":"The id of a record from the conflicts, which wins its address and kind."}}}}`),
		Call:       c.reduce,
	}}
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
	list, err := c.read(s)
	if err != nil {
		return "", err
	}
	if a.Pick != "" {
		if list, err = c.pick(s, list, a.Pick); err != nil {
			return "", err
		}
	}
	unitList, err := c.units.Units(ctx, s.Project())
	if err != nil {
		return "", err
	}
	owner := func(addr string) string {
		if n, err := units.ParseAddr(addr); err == nil {
			if u, ok := units.RangeOwner(unitList, n); ok {
				return u.ID
			}
		}
		return ""
	}
	merged, conflicts := records.Reduce(list, owner)
	if err := c.write(s, merged, conflicts); err != nil {
		return "", err
	}
	return summary(c.cfg.Dir, len(list), merged, conflicts), nil
}

// read gives the records of every session's file in the work tree. The reducer's own files and the rejected
// records are left out.
func (c *Capability) read(s *gateway.Session) ([]records.Record, error) {
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := strings.TrimSuffix(c.cfg.Dir, "/")
	entries, err := fs.ReadDir(root.FS(), dir)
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
			return nil, fmt.Errorf("%s/%s is larger than %d bytes", dir, n, maxFile)
		}
		b, err := root.ReadFile(path.Join(dir, n))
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

// pick adds the lead's record that makes a record win its address and kind.
func (c *Capability) pick(s *gateway.Session, list []records.Record, id string) ([]records.Record, error) {
	i := slices.IndexFunc(list, func(r records.Record) bool { return r.ID == id })
	if i < 0 {
		return nil, fmt.Errorf("no record has the id %q", id)
	}
	p := list[i]
	r := records.Record{
		Addr: p.Addr, Kind: p.Kind, Value: p.Value, Why: "the lead picked " + id, Session: s.ID(),
		TS: c.Now().UTC(), Supersedes: id, Lead: true,
	}
	if err := c.add(s, s.ID()+".jsonl", r); err != nil {
		return nil, err
	}
	return c.read(s)
}

// write writes the merged records and the conflicts.
func (c *Capability) write(s *gateway.Session, merged []records.Record, conflicts []records.Conflict) error {
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(strings.TrimSuffix(c.cfg.Dir, "/"), 0o770); err != nil {
		return err
	}
	return errors.Join(
		root.WriteFile(c.cfg.Dir+MergedFile, records.Lines(merged), 0o660),
		root.WriteFile(c.cfg.Dir+ConflictsFile, records.Markdown(conflicts), 0o660),
	)
}

// summary tells the lead what reduce_records wrote.
func summary(dir string, n int, merged []records.Record, conflicts []records.Conflict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Merged %d records into %d in %s%s. %d conflicts are in %s%s. Save to commit them.",
		n, len(merged), dir, MergedFile, len(conflicts), dir, ConflictsFile)
	for i, cf := range conflicts {
		if i == maxListed {
			fmt.Fprintf(&b, "\n%d more conflicts are in the file.", len(conflicts)-maxListed)
			break
		}
		ids := make([]string, 0, len(cf.Records))
		for _, r := range cf.Records {
			ids = append(ids, r.ID)
		}
		fmt.Fprintf(&b, "\n%s %s: records %s. Pick one with reduce_records and pick.", cf.Addr, cf.Kind, strings.Join(ids, ", "))
	}
	return b.String()
}

// Policy denies the reducer's files to every branch but the lead's.
func (c *Capability) Policy(p gateway.Project, branch string, pol *gate.Policy) error {
	l, err := c.units.LeadOf(p.Name)
	if err != nil {
		return err
	}
	if l == nil || l.Branch != branch {
		pol.DeniedPaths = append(pol.DeniedPaths, c.cfg.Dir+MergedFile, c.cfg.Dir+ConflictsFile)
	}
	return nil
}
