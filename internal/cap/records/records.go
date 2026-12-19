// Package records is the records capability (docs/design.md, sections 9.2 and 14d). It turns a server's tool calls
// into records in the work tree, keeps records outside the session's claim apart, and lets the lead merge them with
// the generic records reducer.
package records

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"sync"
	"time"

	storecap "github.com/Altirix/switchboard/internal/cap/store"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/store"
	"github.com/Altirix/switchboard/internal/units"
)

// Name is the capability's name.
const Name = "records"

// The files that the reducer writes in a records folder. Only the lead's branch may push them.
const (
	MergedFile    = "merged.jsonl"
	ConflictsFile = "conflicts.md"
	rejectedFile  = "rejected-"
	maxFile       = 16 << 20
	maxListed     = 20
	// nextKey is the session value with the number of the session's next record.
	nextKey = "records.next"
)

// Capability is the records capability of one kind.
type Capability struct {
	cfg   gateway.RecordsConfig
	units *unitscap.Manager
	// store finds a sample's sha256, for a folder of {sha8}. It is nil when the folder has no template.
	store *store.Store
	book  *Book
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
	c := &Capability{cfg: *env.Kind.Records, units: unitscap.Open(env.Config, env.State), book: OpenBook(env.Config, env.State), Now: time.Now}
	if _, templated := gateway.RecordsBase(c.cfg.Dir); templated {
		c.store = storecap.Open(env.Config)
	}
	c.units.AddSubmitCheck(env.KindName, Name, c.submitted)
	return c, nil
}

// Name gives the capability's name.
func (c *Capability) Name() string { return Name }

// where says where an address belongs for a session.
type where struct {
	// unit owns the address, and sample is its sample. Without an owner, sample is the sample of a unit that the
	// session holds.
	unit, sample string
	// owned is true when the session may write a record there: it holds the owner, or no unit owns the address and
	// it holds any unit. The lead may write anywhere.
	owned, lead bool
}

// Called writes a record for a call of a mapped tool. A record outside the session's claim, or without a sample when
// each sample has a folder, goes to rejected-<session>.jsonl, and the agent gets a notice (docs/design.md, section
// 9.2).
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
	w, err := c.where(ctx, s, a)
	if err != nil {
		s.Log().Error("cannot check the claim of a record", "error", err.Error())
		return
	}
	r.Unit, r.Lead = w.unit, w.lead
	dir, err := c.folder(s.Project().Name, w.sample)
	file, note := s.ID()+".jsonl", ""
	switch {
	case err != nil:
		dir, _ = gateway.RecordsBase(c.cfg.Dir)
		file = rejectedFile + file
		note = fmt.Sprintf("the %s record at %s has no sample (%v), so it went to %s%s. Claim the unit of a sample first: call list_units.",
			r.Kind, r.Addr, err, dir, file)
	case !w.owned:
		file = rejectedFile + file
		note = fmt.Sprintf("the %s record at %s is outside your claim, so it went to %s%s. Claim the unit that owns the address first: call list_units.",
			r.Kind, r.Addr, dir, file)
	}
	if err := c.add(s, dir+file, r); err != nil {
		s.Log().Error("cannot write a record", "error", err.Error())
		return
	}
	if note != "" {
		s.Notify(note)
	}
}

func (c *Capability) where(ctx context.Context, s *gateway.Session, a uint64) (where, error) {
	p := s.Project()
	list, err := c.units.Units(ctx, p)
	if err != nil {
		return where{}, err
	}
	claims, err := c.units.Claims(ctx, p.Name)
	if err != nil {
		return where{}, err
	}
	l, err := c.units.LeadOf(ctx, p.Name)
	if err != nil {
		return where{}, err
	}
	w := where{lead: l != nil && l.Session == s.ID()}
	mine := func(unit string) bool {
		return slices.ContainsFunc(claims, func(cl unitscap.Claim) bool {
			return cl.Session == s.ID() && cl.Parked.IsZero() && (unit == "" || cl.Unit == unit)
		})
	}
	if u, ok := units.RangeOwner(list, a); ok {
		w.unit, w.sample, w.owned = u.ID, u.Sample, mine(u.ID) || w.lead
		return w, nil
	}
	w.owned = mine("") || w.lead
	for _, u := range list {
		if u.Sample != "" && mine(u.ID) {
			w.sample = u.Sample
			break
		}
	}
	return w, nil
}

// add appends a record to a file of the work tree. The record gets the session's next number.
func (c *Capability) add(s *gateway.Session, name string, r records.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return err
	}
	defer root.Close()
	n, ok := s.Value(nextKey).(int)
	if !ok {
		if n, err = c.count(root, s.ID()); err != nil {
			return err
		}
		n++
	}
	r.ID = fmt.Sprintf("%s/%d", s.ID(), n)
	if err := root.MkdirAll(path.Dir(name), 0o770); err != nil {
		return err
	}
	f, err := workspace.OpenFile(root, name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o660)
	if err != nil {
		return err
	}
	_, err = f.Write(records.Lines([]records.Record{r}))
	if err = errors.Join(err, f.Close()); err == nil {
		s.SetValue(nextKey, n+1)
	}
	return err
}

// count gives the number of records that a session's files in the work tree hold, so a session that starts again
// on its branch goes on with its numbers.
func (c *Capability) count(root *os.Root, session string) (int, error) {
	n := 0
	for _, dir := range c.folders(root, true) {
		for _, file := range []string{session + ".jsonl", rejectedFile + session + ".jsonl"} {
			b, err := workspace.ReadFile(root, dir+file, maxFile)
			switch {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				return 0, err
			default:
				n += bytes.Count(b, []byte{'\n'})
			}
		}
	}
	return n, nil
}
