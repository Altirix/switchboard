package units

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/store"
	"github.com/Altirix/switchboard/internal/units"
)

// Manager keeps the units and claims of every project of a gateway. The capability of each kind and the portal share
// it, so one lock covers both.
type Manager struct {
	cfg   *gateway.Config
	git   gitx.Git
	store *store.Store
	// Now is the clock. Tests change it before the first claim.
	Now func() time.Time

	mu     sync.Mutex
	tables map[string]*Table
	found  map[string]discovered
}

// discovered is the units of a project's base branch at one commit.
type discovered struct {
	commit string
	units  []units.Unit
}

var (
	openMu sync.Mutex
	opened = map[string]*Manager{}
)

// Open gives the manager of a gateway config. Every caller with the same state folder gets the same Manager.
func Open(cfg *gateway.Config) *Manager {
	openMu.Lock()
	defer openMu.Unlock()
	root := filepath.Clean(cfg.StateDir)
	if m, ok := opened[root]; ok {
		return m
	}
	m := newManager(cfg)
	opened[root] = m
	return m
}

// newManager makes a manager that no other caller shares.
func newManager(cfg *gateway.Config) *Manager {
	return &Manager{
		cfg: cfg, git: gitx.Git{Path: cfg.Git}, store: store.Open(cfg.StateDir), Now: time.Now,
		tables: map[string]*Table{}, found: map[string]discovered{},
	}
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
		list = append(list, units.ForSamples(in, *k.Units.Samples)...)
	}
	return list, nil
}

// discover runs the rules over the files of the base branch in the project's cache. A project whose cache or base
// branch does not exist yet has no discovered units.
func (m *Manager) discover(ctx context.Context, p gateway.Project, rules []units.Rule) ([]units.Unit, error) {
	if len(rules) == 0 {
		return nil, nil
	}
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
	if ok && d.commit == commit {
		return d.units, nil
	}
	out, err := m.git.Run(ctx, cache, "ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return nil, err
	}
	files := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	list := units.Discover(files, rules)
	m.mu.Lock()
	m.found[p.Name] = discovered{commit: commit, units: list}
	m.mu.Unlock()
	return list, nil
}

// claimsFile is the format of projects/<p>/claims.json.
type claimsFile struct {
	Version int `json:"version"`
	Table
}

func (m *Manager) claimsPath(project string) string {
	return filepath.Join(m.projectDir(project), "claims.json")
}

// with runs f on a project's claim table under the lock. When f reports a change, with saves the table. The first
// load after a start parks every claim: no session lives through a gateway restart in this version.
func (m *Manager) with(project string, f func(t *Table) (bool, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tables[project]
	changed := false
	if !ok {
		loaded, err := m.load(project)
		if err != nil {
			return err
		}
		t = loaded
		for _, c := range t.Claims {
			changed = t.Park(c.Session, m.Now().UTC()) || changed
		}
		m.tables[project] = t
	}
	changed = t.Expire(m.Now().UTC()) || changed
	did, err := f(t)
	if !changed && !did {
		return err
	}
	if serr := m.save(project, t); serr != nil {
		return errors.Join(err, serr)
	}
	return err
}

// read runs f on a project's claim table under the lock, for a caller that does not change it.
func (m *Manager) read(project string, f func(t *Table)) error {
	return m.with(project, func(t *Table) (bool, error) {
		f(t)
		return false, nil
	})
}

func (m *Manager) load(project string) (*Table, error) {
	b, err := os.ReadFile(m.claimsPath(project))
	if errors.Is(err, fs.ErrNotExist) {
		return &Table{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f claimsFile
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", m.claimsPath(project), err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("%s: version %d is not known", m.claimsPath(project), f.Version)
	}
	return &f.Table, nil
}

func (m *Manager) save(project string, t *Table) error {
	if err := os.MkdirAll(m.projectDir(project), 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(claimsFile{Version: 1, Table: *t}, "", "  ")
	if err != nil {
		return err
	}
	return gateway.WriteFileAtomic(m.claimsPath(project), append(b, '\n'))
}

// Claims gives the claims of a project, for the portal.
func (m *Manager) Claims(project string) ([]Claim, error) {
	var out []Claim
	err := m.read(project, func(t *Table) { out = append(out, t.Claims...) })
	return out, err
}

// ErrNotHeld says that no session holds the unit.
var ErrNotHeld = errors.New("no session holds this unit")

// Break takes a unit from its holder (docs/design.md, section 9.4). The holder may not take it again. Its work stays on
// its branch: the gate refuses a later push of the unit's files.
func (m *Manager) Break(project, unit string) (Claim, error) {
	var c Claim
	err := m.with(project, func(t *Table) (bool, error) {
		var ok bool
		c, ok = t.Break(unit)
		if !ok {
			return false, ErrNotHeld
		}
		return true, nil
	})
	return c, err
}
