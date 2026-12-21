package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"time"

	"github.com/Altirix/switchboard/internal/build"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/store"
)

// Entry is the cache of one sample for one profile and version.
type Entry struct {
	Sample  string `json:"sample"`
	SHA256  string `json:"sha256"`
	Profile string `json:"profile"`
	Version string `json:"version"`
	State   string `json:"state"`
	// Path is the entry's folder, when it is ready.
	Path    string    `json:"path,omitempty"`
	Files   int       `json:"files,omitempty"`
	Bytes   int64     `json:"bytes,omitempty"`
	Built   time.Time `json:"built,omitzero"`
	Started time.Time `json:"started,omitzero"`
	Error   string    `json:"error,omitempty"`
}

// Manifest is the manifest.json of an entry.
type Manifest struct {
	Sample  string            `json:"sample"`
	SHA256  string            `json:"sha256"`
	Profile string            `json:"profile"`
	Version string            `json:"version"`
	Built   time.Time         `json:"built"`
	Files   map[string]string `json:"files"`
	Bytes   int64             `json:"bytes"`
}

// Manager builds and finds the cache entries of every project of a gateway.
type Manager struct {
	*build.Builder
	cfg   *gateway.Config
	store *store.Store
}

// maxBuilds is how many builds run at once on one gateway.
const maxBuilds = 2

// NewManager makes the cache manager of a gateway, which finds the samples in samples. Main makes one, for every
// kind and the portal.
func NewManager(cfg *gateway.Config, samples *store.Store) *Manager {
	return &Manager{Builder: build.NewBuilder(cfg, maxBuilds), cfg: cfg, store: samples}
}

// key is the folder of an entry.
func (m *Manager) key(p gateway.Project, c *gateway.CacheConfig, sum string) string {
	v := sha256.Sum256([]byte(c.Version))
	return filepath.Join(gateway.ProjectDir(m.cfg.StateDir, p.Name), "cache", sum, c.Profile+"-"+hex.EncodeToString(v[:6]))
}

// sample gives the cache config of a project's kind and one of its samples.
func (m *Manager) sample(p gateway.Project, name string) (*gateway.CacheConfig, store.Sample, error) {
	k, ok := m.cfg.Kinds[p.Kind]
	if !ok || k.Cache == nil {
		return nil, store.Sample{}, fmt.Errorf("the kind of project %s has no cache", p.Name)
	}
	s, err := m.store.Get(p.Name, name)
	return k.Cache, s, err
}

// Entry gives the state of a sample's entry.
func (m *Manager) Entry(p gateway.Project, name string) (Entry, error) {
	c, s, err := m.sample(p, name)
	if err != nil {
		return Entry{}, err
	}
	dir := m.key(p, c, s.SHA256)
	return entry(c, s, dir, m.State(dir)), nil
}

// States gives the state of the entry of each sample in list, by the sample's name, or nil when the project's kind
// has no cache.
func (m *Manager) States(p gateway.Project, list []store.Sample) map[string]string {
	c := m.cfg.Kinds[p.Kind].Cache
	if c == nil {
		return nil
	}
	out := make(map[string]string, len(list))
	for _, s := range list {
		out[s.Name] = m.State(m.key(p, c, s.SHA256)).State
	}
	return out
}

func entry(c *gateway.CacheConfig, s store.Sample, dir string, st build.State) Entry {
	e := Entry{
		Sample: s.Name, SHA256: s.SHA256, Profile: c.Profile, Version: c.Version, State: st.State,
		Files: len(st.Files), Bytes: st.Bytes, Built: st.Built, Started: st.Started, Error: st.Error,
	}
	if st.State == build.StateReady {
		e.Path = dir
	}
	return e
}

// Build starts the build of a sample's entry, unless it is ready or building. It does not wait for the build. run
// runs the build on the runner, or is nil.
func (m *Manager) Build(p gateway.Project, name string, run gateway.BuildRunner) (Entry, error) {
	c, s, err := m.sample(p, name)
	if err != nil {
		return Entry{}, err
	}
	dir := m.key(p, c, s.SHA256)
	st := m.Start(dir, build.Job{
		Project: p, Timeout: time.Duration(c.Timeout), MaxBytes: c.MaxBytes,
		Builder: runner.BuilderCache, Command: c.Command, Env: c.Env,
		Vars: map[string]string{runner.VarSample: s.Path, runner.VarName: s.Name, runner.VarSHA256: s.SHA256},
		Manifest: func(files map[string]string, bytes int64, built time.Time) any {
			return Manifest{Sample: s.Name, SHA256: s.SHA256, Profile: c.Profile, Version: c.Version, Built: built, Files: files, Bytes: bytes}
		},
		Log:    []any{"project", p.Name, "sample", s.Name, "entry", dir},
		Runner: run,
	})
	return entry(c, s, dir, st), nil
}

// ErrBuilding refuses to purge an entry while it builds.
var ErrBuilding = build.ErrBuilding

// Purge deletes a sample's entry, so the next build makes it again.
func (m *Manager) Purge(p gateway.Project, name string) error {
	c, s, err := m.sample(p, name)
	if err != nil {
		return err
	}
	return m.Builder.Purge(m.key(p, c, s.SHA256))
}
