// Package records is the records capability (docs/design.md, sections 9.2 and 14d). It turns a server's tool calls
// into records in the work tree, keeps records outside the session's claim apart, and lets the lead merge them with
// the generic records reducer.
package records

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sync"
	"time"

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

// New gives the capability's factory. Every kind shares the units manager, the book and the sample store.
func New(m *unitscap.Manager, book *Book, samples *store.Store) gateway.Factory {
	return func(env gateway.CapabilityEnv) (gateway.Capability, error) {
		if env.Kind.Records == nil {
			return nil, errors.New("the records capability needs records.tools")
		}
		c := &Capability{cfg: *env.Kind.Records, units: m, book: book, Now: time.Now}
		if _, templated := gateway.RecordsBase(c.cfg.Dir); templated {
			c.store = samples
		}
		c.units.AddSubmitCheck(env.KindName, Name, c.submitted)
		return c, nil
	}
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
	if err := c.add(ctx, s, dir+file, r, file != s.ID()+".jsonl"); err != nil {
		s.Log().Error("cannot write a record", "error", err.Error())
		s.Notify(fmt.Sprintf("the gateway could not write the %s record at %s: %v. Call the tool again.", r.Kind, r.Addr, err))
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

// add puts a record in the journal, then appends it to a file of the work tree. The journal gives it the session's
// next number.
func (c *Capability) add(ctx context.Context, s *gateway.Session, name string, r records.Record, rejected bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, err := c.book.write(ctx, s.Project().Name, r, rejected)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(path.Dir(name), 0o770); err != nil {
		return err
	}
	f, err := workspace.OpenFile(root, name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o660)
	if err != nil {
		return err
	}
	_, err = f.Write(records.Lines([]records.Record{r}))
	return errors.Join(err, f.Close())
}
