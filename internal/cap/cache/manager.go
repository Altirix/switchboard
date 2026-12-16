package cache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	storecap "github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/store"
)

// The states of an entry.
const (
	StateNone     = "none"
	StateBuilding = "building"
	StateReady    = "ready"
	StateFailed   = "failed"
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

// ManifestFile is the name of an entry's manifest.
const ManifestFile = "manifest.json"

// job is a build that runs or failed, by entry folder.
type job struct {
	started time.Time
	done    bool
	err     error
}

// Manager builds and finds the cache entries of every project of a gateway.
type Manager struct {
	cfg   *gateway.Config
	store *store.Store
	// Log gets the start and end of each build.
	Log *slog.Logger
	// Now is the clock. Tests change it.
	Now func() time.Time

	// ctx outlives the request that starts a build: a build ends by its timeout, not with its request.
	ctx   context.Context //nolint:containedctx // A build runs after its request ends.
	slots chan struct{}
	mu    sync.Mutex
	jobs  map[string]*job
	wg    sync.WaitGroup
}

// maxBuilds is how many builds run at once on one gateway.
const maxBuilds = 2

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
	m := &Manager{
		cfg: cfg, store: storecap.Open(cfg), Log: slog.New(slog.DiscardHandler), Now: time.Now, ctx: context.Background(),
		slots: make(chan struct{}, maxBuilds), jobs: map[string]*job{},
	}
	opened[root] = m
	return m
}

// Wait returns when no build runs.
func (m *Manager) Wait() { m.wg.Wait() }

func (m *Manager) projectDir(project string) string {
	return filepath.Join(m.cfg.StateDir, "projects", project)
}

// key is the folder of an entry.
func (m *Manager) key(p gateway.Project, c *gateway.CacheConfig, sum string) string {
	v := sha256.Sum256([]byte(c.Version))
	return filepath.Join(m.projectDir(p.Name), "cache", sum, c.Profile+"-"+hex.EncodeToString(v[:6]))
}

// config gives the cache config of a project's kind.
func (m *Manager) config(p gateway.Project) (*gateway.CacheConfig, error) {
	k, ok := m.cfg.Kinds[p.Kind]
	if !ok || k.Cache == nil {
		return nil, fmt.Errorf("the kind of project %s has no cache", p.Name)
	}
	return k.Cache, nil
}

// Entry gives the state of a sample's entry.
func (m *Manager) Entry(p gateway.Project, name string) (Entry, error) {
	c, err := m.config(p)
	if err != nil {
		return Entry{}, err
	}
	s, err := m.store.Get(p.Name, name)
	if err != nil {
		return Entry{}, err
	}
	return m.entry(p, c, s), nil
}

func (m *Manager) entry(p gateway.Project, c *gateway.CacheConfig, s store.Sample) Entry {
	dir := m.key(p, c, s.SHA256)
	e := Entry{Sample: s.Name, SHA256: s.SHA256, Profile: c.Profile, Version: c.Version, State: StateNone}
	if b, err := os.ReadFile(filepath.Join(dir, ManifestFile)); err == nil { //nolint:gosec // G304: the path is in the state folder.
		var man Manifest
		if json.Unmarshal(b, &man) == nil {
			e.State, e.Path, e.Files, e.Bytes, e.Built = StateReady, dir, len(man.Files), man.Bytes, man.Built
			return e
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.jobs[dir]; j != nil {
		e.Started = j.started
		switch {
		case !j.done:
			e.State = StateBuilding
		case j.err != nil:
			e.State, e.Error = StateFailed, j.err.Error()
		}
	}
	return e
}

// Build starts the build of a sample's entry, unless it is ready or building. It does not wait for the build.
func (m *Manager) Build(p gateway.Project, name string) (Entry, error) {
	c, err := m.config(p)
	if err != nil {
		return Entry{}, err
	}
	s, err := m.store.Get(p.Name, name)
	if err != nil {
		return Entry{}, err
	}
	e := m.entry(p, c, s)
	if e.State == StateReady || e.State == StateBuilding {
		return e, nil
	}
	dir := m.key(p, c, s.SHA256)
	j := &job{started: m.Now().UTC()}
	m.mu.Lock()
	if old := m.jobs[dir]; old != nil && !old.done {
		m.mu.Unlock()
		return m.entry(p, c, s), nil
	}
	m.jobs[dir] = j
	m.mu.Unlock()
	m.wg.Go(func() {
		err := m.run(p, c, s, dir)
		if err != nil {
			m.Log.Error("cache build failed", "project", p.Name, "sample", s.Name, "error", err.Error())
		} else {
			m.Log.Info("cache build done", "project", p.Name, "sample", s.Name, "entry", dir)
		}
		m.mu.Lock()
		j.done, j.err = true, err
		if err == nil {
			delete(m.jobs, dir)
		}
		m.mu.Unlock()
	})
	return m.entry(p, c, s), nil
}

// ErrBuilding refuses to purge an entry while it builds.
var ErrBuilding = errors.New("the cache of this sample is building: wait for the build to end")

// Purge deletes a sample's entry, so the next build makes it again.
func (m *Manager) Purge(p gateway.Project, name string) error {
	c, err := m.config(p)
	if err != nil {
		return err
	}
	s, err := m.store.Get(p.Name, name)
	if err != nil {
		return err
	}
	dir := m.key(p, c, s.SHA256)
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.jobs[dir]; j != nil && !j.done {
		return ErrBuilding
	}
	delete(m.jobs, dir)
	return os.RemoveAll(dir)
}

// run builds one entry: it waits for a slot, runs the builder, checks its output and renames it into place. It does
// not use the context of the request that started the build: a client that goes away must not stop it.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached build; nolintlint sees no issue here.
func (m *Manager) run(p gateway.Project, c *gateway.CacheConfig, s store.Sample, dir string) error {
	m.slots <- struct{}{}
	defer func() { <-m.slots }()
	id := strings.ToUpper(rand.Text())
	work := runnerBuildDir(m.projectDir(p.Name), id)
	out := filepath.Join(work, "out")
	if err := os.MkdirAll(out, 0o770); err != nil { //nolint:gosec // G301: the build's user writes it through the group.
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	ctx, cancel := context.WithTimeout(m.ctx, time.Duration(c.Timeout))
	defer cancel()
	repl := strings.NewReplacer("{sample}", s.Path, "{out}", out, "{name}", s.Name, "{sha256}", s.SHA256)
	cmd := make([]string, len(c.Command))
	for i, a := range c.Command {
		cmd[i] = repl.Replace(a)
	}
	env := make([]string, 0, len(c.Env))
	for k, v := range c.Env {
		env = append(env, k+"="+repl.Replace(v))
	}
	if err := m.exec(ctx, p, id, work, cmd, env); err != nil {
		return err
	}
	man, err := manifest(out, c.MaxBytes)
	if err != nil {
		return err
	}
	man.Sample, man.SHA256, man.Profile, man.Version, man.Built = s.Name, s.SHA256, c.Profile, c.Version, m.Now().UTC()
	b, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, ManifestFile), append(b, '\n'), 0o640); err != nil { //nolint:gosec // G306: sessions read it through the group.
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(out, dir)
}

// runnerBuildDir is the folder of a build. The runner checks that a build's folder is this one.
func runnerBuildDir(projectDir, id string) string { return runner.BuildDir(projectDir, id) }

// exec runs the builder: through the runner when the gateway has one, else as a child of the gateway.
func (m *Manager) exec(ctx context.Context, p gateway.Project, id, work string, cmd, env []string) error {
	if m.cfg.Runner != nil {
		code, err := runner.Build(ctx, m.cfg.Runner.Socket, runner.Request{Kind: p.Kind, Project: p.Name, Session: id, Dir: work, Command: cmd, Env: env})
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("the build took longer than its timeout: %w", errors.Join(ctx.Err(), err))
		case err != nil:
			return err
		case code != 0:
			return fmt.Errorf("the builder ended with code %d. Its output is in the journal of unit switchboard-build-%s", code, strings.ToLower(id))
		}
		return nil
	}
	return local(ctx, work, cmd, env)
}

// manifest checks a build's output and lists its files with their sha256. A link, or more than max bytes, fails it.
func manifest(out string, maxBytes int64) (Manifest, error) {
	man := Manifest{Files: map[string]string{}}
	err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(out, path)
		switch {
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("the build made %s, which is not a regular file", rel)
		}
		f, err := os.Open(path) //nolint:gosec // G304: the path is in the build's folder.
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return err
		}
		man.Bytes += n
		if man.Bytes > maxBytes {
			return fmt.Errorf("the build made more than %d bytes", maxBytes)
		}
		man.Files[filepath.ToSlash(rel)] = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	return man, err
}
