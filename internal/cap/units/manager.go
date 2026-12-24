package units

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/cap/kit"
	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/store"
	"github.com/Altirix/switchboard/internal/units"
)

// Manager keeps the units and claims of every project of a gateway. The capability of each kind and the portal share
// it, so one lock covers both.
type Manager struct {
	cfg   *gateway.Config
	git   gitx.Git
	store *store.Store
	// relay keeps the relay's reports, for a kind whose pushes go through the relay.
	relay *relaycap.Book
	// Now is the clock. Tests change it before the first claim.
	Now func() time.Time

	tables *kit.States[claimsFile]
	mu     sync.Mutex
	found  map[string]discovered
	// checks are the submit checks of other capabilities, by kind, then by capability.
	checks map[string]map[string]SubmitCheck
}

// SubmitCheck is a check of another capability before a unit is ready, such as the shared capability's stale check.
// An error says why the unit is not ready, and what to do.
type SubmitCheck func(ctx context.Context, s *gateway.Session, u units.Unit) error

// AddSubmitCheck adds a capability's check to unit_submit for a kind. A second call of the same capability
// replaces its check.
func (m *Manager) AddSubmitCheck(kind, capability string, f SubmitCheck) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checks[kind] == nil {
		m.checks[kind] = map[string]SubmitCheck{}
	}
	m.checks[kind][capability] = f
}

// submitChecks gives the checks of a kind, in the order of their capability's name.
func (m *Manager) submitChecks(kind string) []SubmitCheck {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SubmitCheck, 0, len(m.checks[kind]))
	for _, name := range slices.Sorted(maps.Keys(m.checks[kind])) {
		out = append(out, m.checks[kind][name])
	}
	return out
}

// discovered is the units of a project's base branch at one commit, by the rules of one kind.
type discovered struct {
	kind   string
	commit string
	units  []units.Unit
	// planErr says why the plan on the base branch was left out, or is nil.
	planErr error
}

// relayOf gives the relay's book when the kind's pushes go through the relay, or nil.
func (m *Manager) relayOf(k gateway.Kind) *relaycap.Book {
	if k.Has(relaycap.Name) {
		return m.relay
	}
	return nil
}

// claimTables is the collection of the claim tables, by project.
const claimTables state.Coll[claimsFile] = state.ProjectScope + "claims"

// NewManager makes the manager of a gateway, its store, its sample store and the relay's book. Main makes one, for
// every kind and the portal.
func NewManager(cfg *gateway.Config, st *state.Store, samples *store.Store, relay *relaycap.Book) *Manager {
	m := &Manager{
		cfg: cfg, git: gitx.Git{Path: cfg.Git}, store: samples, relay: relay, Now: time.Now,
		found: map[string]discovered{}, checks: map[string]map[string]SubmitCheck{},
		tables: &kit.States[claimsFile]{
			Store: st, Dir: cfg.StateDir, Coll: claimTables, File: "claims.json",
			New: func() *claimsFile { return &claimsFile{Version: 1} },
			Check: func(f *claimsFile) error {
				if f.Version != 1 {
					return fmt.Errorf("version %d is not known", f.Version)
				}
				return nil
			},
		},
	}
	// No session lives through a gateway restart in this version, so the first use after a start parks every claim.
	m.tables.First = func(f *claimsFile) bool {
		changed := false
		for _, c := range f.Claims {
			changed = f.Park(c.Session, m.Now().UTC()) || changed
		}
		return changed
	}
	return m
}

// gitTimeout bounds the git calls of unit discovery.
const gitTimeout = 30 * time.Second

func (m *Manager) projectDir(project string) string {
	return filepath.Join(m.cfg.StateDir, "projects", project)
}

// Units gives the units of a project: the discovered units of its base branch, then one for each sample.
func (m *Manager) Units(ctx context.Context, p gateway.Project) ([]units.Unit, error) {
	k, ok := m.cfg.Kinds[p.Kind]
	if !ok || k.Units == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	list, err := m.discover(ctx, p, k.Units.Discover)
	if err != nil {
		return nil, err
	}
	if k.Units.Samples != nil {
		samples, err := m.store.List(p.Name)
		if err != nil {
			return nil, err
		}
		in := make([]units.Sample, 0, len(samples))
		for _, s := range samples {
			in = append(in, units.Sample{Name: s.Name, SHA256: s.SHA256})
		}
		list = slices.Concat(list, units.ForSamples(in, *k.Units.Samples)) // Every caller shares the discovered list.
	}
	return list, nil
}

// discover runs the rules over the files of the base branch in the project's cache. A project whose cache or base
// branch does not exist yet has no discovered units.
func (m *Manager) discover(ctx context.Context, p gateway.Project, rules []units.Rule) ([]units.Unit, error) {
	cache := workspace.CacheDir(m.projectDir(p.Name))
	if _, err := os.Stat(cache); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	commit, err := m.git.RevParse(ctx, cache, "refs/heads/"+p.BaseBranch)
	if err != nil || commit == "" {
		return nil, err
	}
	m.mu.Lock()
	d, ok := m.found[p.Name]
	m.mu.Unlock()
	if ok && d.commit == commit && d.kind == p.Kind {
		return d.units, nil
	}
	out, err := m.git.Run(ctx, cache, "ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return nil, err
	}
	files := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	list := units.Discover(files, rules)
	var planErr error
	if slices.Contains(files, units.PlanFile) {
		// A read that fails, such as at the end of a request, says nothing of the plan. Units without the plan would
		// open its paths at the gate.
		b, err := m.git.Run(ctx, cache, "cat-file", "blob", commit+":"+units.PlanFile)
		if err != nil {
			return nil, err
		}
		var plan units.Plan
		plan, planErr = parsePlan(b)
		list = units.Merge(list, plan)
	}
	m.mu.Lock()
	m.found[p.Name] = discovered{kind: p.Kind, commit: commit, units: list, planErr: planErr}
	m.mu.Unlock()
	return list, nil
}

// parsePlan reads a plan. A plan that is not valid is left out whole: the error says why.
func parsePlan(b string) (units.Plan, error) {
	if len(b) > maxPlanBytes {
		return units.Plan{}, fmt.Errorf("%s is over %d KiB", units.PlanFile, maxPlanBytes>>10)
	}
	p, err := units.ParsePlan([]byte(b))
	if err != nil {
		return units.Plan{}, err
	}
	return p, nil
}

// maxPlanBytes is the largest plan file.
const maxPlanBytes = 1 << 20

// PlanError says why the plan on a project's base branch is left out, or is nil.
func (m *Manager) PlanError(project string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.found[project].planErr
}

// claimsFile is the format of projects/<p>/claims.json.
type claimsFile struct {
	Version int `json:"version"`
	Table
}

// with runs f on a project's claim table in one transaction. When f reports a change, with saves the table. When f
// fails, nothing is saved.
func (m *Manager) with(ctx context.Context, project string, f func(t *Table) (bool, error)) error {
	return m.tables.With(ctx, project, func(cf *claimsFile) (bool, error) {
		expired := cf.Expire(m.Now().UTC())
		did, err := f(&cf.Table)
		return expired || did, err
	})
}

// Prepare readies a project's claim table for TableIn. It parks the claims at the first use after a start.
func (m *Manager) Prepare(ctx context.Context, project string) error {
	return m.tables.Prepare(ctx, project)
}

// TableIn reads a project's claim table in a transaction of another capability, so that the capability can check a
// holder in the same transaction as its own change. Call Prepare before the transaction.
func (m *Manager) TableIn(tx *state.Tx, project string) (*Table, error) {
	cf, err := m.tables.Get(tx, project)
	if err != nil {
		return nil, err
	}
	return &cf.Table, nil
}

// Store is the store of the claim tables.
func (m *Manager) Store() *state.Store { return m.tables.Store }

// read runs f on a project's claim table, for a caller that does not change it.
func (m *Manager) read(ctx context.Context, project string, f func(t *Table)) error {
	return m.with(ctx, project, func(t *Table) (bool, error) {
		f(t)
		return false, nil
	})
}

// Claims gives the claims of a project, for the portal.
func (m *Manager) Claims(ctx context.Context, project string) ([]Claim, error) {
	var out []Claim
	err := m.read(ctx, project, func(t *Table) { out = append(out, t.Claims...) })
	return out, err
}

// ReadyUnits gives the ready marks of a project, for the portal.
func (m *Manager) ReadyUnits(ctx context.Context, project string) ([]Ready, error) {
	var out []Ready
	err := m.read(ctx, project, func(t *Table) { out = append(out, t.Ready...) })
	return out, err
}

// ClearReady drops the ready mark of a unit, as the owner does after a review. It reports whether there was one.
func (m *Manager) ClearReady(ctx context.Context, project, unit string) (bool, error) {
	var had bool
	err := m.with(ctx, project, func(t *Table) (bool, error) {
		had = t.Unready(unit)
		return had, nil
	})
	return had, err
}

// SetLead makes a session the project's lead, in place of any other. An empty session clears the lead.
func (m *Manager) SetLead(ctx context.Context, project, session, branch string) error {
	return m.with(ctx, project, func(t *Table) (bool, error) {
		if session == "" {
			changed := t.Lead != nil
			t.Lead = nil
			return changed, nil
		}
		t.Lead = &Lead{Session: session, Branch: branch}
		return true, nil
	})
}

// LeadOf gives the project's lead, or nil.
func (m *Manager) LeadOf(ctx context.Context, project string) (*Lead, error) {
	var l *Lead
	err := m.read(ctx, project, func(t *Table) {
		if t.Lead != nil {
			c := *t.Lead
			l = &c
		}
	})
	return l, err
}

// IsLead reports whether a session is its project's lead.
func (m *Manager) IsLead(ctx context.Context, s *gateway.Session) (bool, error) {
	lead := false
	err := m.read(ctx, s.Project().Name, func(t *Table) { lead = t.IsLead(s.ID()) })
	return lead, err
}

// Reservations gives the project's reservations, for the portal.
func (m *Manager) Reservations(ctx context.Context, project string) ([]Reservation, error) {
	var out []Reservation
	err := m.read(ctx, project, func(t *Table) { out = append(out, t.Reserved...) })
	return out, err
}

// ErrNotHeld says that no session holds the unit.
var ErrNotHeld = errors.New("no session holds this unit")

// BreakAfterSave breaks a claim as the owner does (docs/design.md, section 9.4). When the holder lives, it first saves
// and pushes the holder's work, so the work reaches the branch while the claim still covers it. A failed save does
// not stop the break. It gives the claim and a note of the save, for the audit. The holder gets a notice.
func (m *Manager) BreakAfterSave(ctx context.Context, live func(id string) (*gateway.Session, bool), project, unit string) (Claim, string, error) {
	var holder Claim
	held := false
	if err := m.read(ctx, project, func(t *Table) { holder, held = t.Holder(unit) }); err != nil {
		return Claim{}, "", err
	}
	if !held {
		return Claim{}, "", ErrNotHeld
	}
	note := "the holder is not live: nothing was saved"
	s, ok := live(holder.Session)
	if ok && holder.Parked.IsZero() {
		saved, err := saveAndPush(ctx, s, "WIP: the owner broke the claim on "+unit, m.relayOf(m.cfg.Kinds[s.Project().Kind]))
		note = saved
		if err != nil {
			note = err.Error()
		}
	}
	c, err := m.Break(ctx, project, unit, holder.Session)
	if err == nil && ok {
		s.Notify("the owner took " + unit + " from this session. " + note + " Work on another unit: call list_units.")
	}
	return c, note, err
}

// ErrHolderChanged says that another session holds a unit now than the one that a change expected.
var ErrHolderChanged = errors.New("another session holds this unit now")

// Break frees a unit and keeps its holder from taking it again. It does not save the holder's work. It breaks the
// claim only when session still holds the unit: a claim that the holder let go and another session took stays.
func (m *Manager) Break(ctx context.Context, project, unit, session string) (Claim, error) {
	var c Claim
	err := m.with(ctx, project, func(t *Table) (bool, error) {
		h, ok := t.Holder(unit)
		switch {
		case !ok:
			return false, ErrNotHeld
		case h.Session != session:
			return false, ErrHolderChanged
		}
		c, _ = t.Break(unit)
		return true, nil
	})
	return c, err
}
