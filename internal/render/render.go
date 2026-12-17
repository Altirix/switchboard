// Package render makes the images of a project's commit, such as board renders, for the portal's render views
// (docs/design.md, section 12.6). The kind's render command runs as a build (package build) on the work tree at the
// commit. Its images are kept by commit and tool version in <project>/renders/, so one commit renders once.
//
// The work tree comes from the project's bare cache, through a private index. The render never changes the cache.
// Git writes symbolic links in the tree as plain files, so the builder cannot read a file outside it through one.
package render

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/build"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/logtext"
)

// The states of a render.
const (
	StateNone     = "none"
	StateBuilding = "building"
	StateReady    = "ready"
	StateFailed   = "failed"
)

// Render is the state of one commit's images.
type Render struct {
	Commit string `json:"commit"`
	State  string `json:"state"`
	// Images are the image files, sorted, when the render is ready. Other files of the build are not shown.
	Images  []string  `json:"images,omitempty"`
	Bytes   int64     `json:"bytes,omitempty"`
	Built   time.Time `json:"built,omitzero"`
	Started time.Time `json:"started,omitzero"`
	Error   string    `json:"error,omitempty"`
}

// Manifest is the manifest.json of a render.
type Manifest struct {
	Commit  string            `json:"commit"`
	Version string            `json:"version"`
	Built   time.Time         `json:"built"`
	Files   map[string]string `json:"files"`
	Bytes   int64             `json:"bytes"`
}

// ManifestFile is the name of a render's manifest.
const ManifestFile = "manifest.json"

// Types gives the Content-Type of each image file that a render view shows, by extension.
var Types = map[string]string{
	".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
}

// ErrNotFound says that the project, the commit or the image does not exist, or the kind has no render view.
var ErrNotFound = errors.New("not found")

// commitID is a full object id.
var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// job is a render that runs or failed, by folder.
type job struct {
	started time.Time
	done    bool
	err     error
}

// maxRenders is how many renders run at once on one gateway.
const maxRenders = 2

// Manager makes and finds the renders of every project of a gateway.
type Manager struct {
	cfg *gateway.Config
	git gitx.Git
	// Log gets the start and end of each render.
	Log *slog.Logger
	// Now is the clock. Tests change it.
	Now func() time.Time

	// ctx outlives the request that starts a render: a render ends by its timeout, not with its request.
	ctx   context.Context //nolint:containedctx // A render runs after its request ends.
	slots chan struct{}
	mu    sync.Mutex
	jobs  map[string]*job
	wg    sync.WaitGroup
}

// New gives the manager of a gateway config. git reads the projects' caches.
func New(cfg *gateway.Config, git gitx.Git) *Manager {
	return &Manager{
		cfg: cfg, git: git, Log: slog.New(slog.DiscardHandler), Now: time.Now, ctx: context.Background(),
		slots: make(chan struct{}, maxRenders), jobs: map[string]*job{},
	}
}

// Wait returns when no render runs.
func (m *Manager) Wait() { m.wg.Wait() }

// View gives the render view of a project's kind.
func (m *Manager) View(p gateway.Project) (*gateway.ViewConfig, error) {
	k, ok := m.cfg.Kinds[p.Kind]
	if !ok || k.View == nil || k.View.Type != gateway.ViewRender {
		return nil, fmt.Errorf("%w: the kind of project %s has no render view", ErrNotFound, p.Name)
	}
	return k.View, nil
}

// Cache is the project's bare cache, which holds its commits.
func (m *Manager) Cache(p gateway.Project) string {
	return workspace.CacheDir(gateway.ProjectDir(m.cfg.StateDir, p.Name))
}

// dir is the folder of a commit's render. A new command or version gives a new folder.
func (m *Manager) dir(p gateway.Project, v *gateway.ViewConfig, commit string) string {
	b, _ := json.Marshal([]any{v.Command, v.Env, v.Version}) // Strings only: it does not fail.
	sum := sha256.Sum256(b)
	return filepath.Join(gateway.ProjectDir(m.cfg.StateDir, p.Name), "renders", commit+"-"+hex.EncodeToString(sum[:6]))
}

// check gives the project's render view, and refuses a commit that is not a full id of a commit in its cache.
func (m *Manager) check(ctx context.Context, p gateway.Project, commit string) (*gateway.ViewConfig, error) {
	v, err := m.View(p)
	if err != nil {
		return nil, err
	}
	if !commitID.MatchString(commit) {
		return nil, fmt.Errorf("%w: %q is not a full commit id", ErrNotFound, commit)
	}
	if _, err := m.git.Run(ctx, m.Cache(p), "cat-file", "-e", commit+"^{commit}"); err != nil {
		return nil, fmt.Errorf("%w: commit %s is not in the cache of project %s", ErrNotFound, commit, p.Name)
	}
	return v, nil
}

// Get gives the state of a commit's render.
func (m *Manager) Get(ctx context.Context, p gateway.Project, commit string) (Render, error) {
	v, err := m.check(ctx, p, commit)
	if err != nil {
		return Render{}, err
	}
	return m.state(m.dir(p, v, commit), commit), nil
}

func (m *Manager) state(dir, commit string) Render {
	r := Render{Commit: commit, State: StateNone}
	if man, err := readManifest(dir); err == nil {
		r.State, r.Bytes, r.Built = StateReady, man.Bytes, man.Built
		for name := range man.Files {
			if Types[strings.ToLower(path.Ext(name))] != "" {
				r.Images = append(r.Images, name)
			}
		}
		slices.Sort(r.Images)
		return r
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.jobs[dir]; j != nil {
		r.Started = j.started
		switch {
		case !j.done:
			r.State = StateBuilding
		case j.err != nil:
			r.State, r.Error = StateFailed, j.err.Error()
		}
	}
	return r
}

func readManifest(dir string) (Manifest, error) {
	var man Manifest
	b, err := os.ReadFile(filepath.Join(dir, ManifestFile)) //nolint:gosec // G304: the path is in the state folder.
	if err == nil {
		err = json.Unmarshal(b, &man)
	}
	return man, err
}

// Start starts the render of a commit, unless it is ready or running. It does not wait for the render.
func (m *Manager) Start(ctx context.Context, p gateway.Project, commit string) (Render, error) {
	v, err := m.check(ctx, p, commit)
	if err != nil {
		return Render{}, err
	}
	dir := m.dir(p, v, commit)
	m.mu.Lock()
	if old := m.jobs[dir]; old != nil && !old.done {
		m.mu.Unlock()
		return m.state(dir, commit), nil
	}
	if _, err := readManifest(dir); err == nil {
		m.mu.Unlock()
		return m.state(dir, commit), nil
	}
	j := &job{started: m.Now().UTC()}
	m.jobs[dir] = j
	m.mu.Unlock()
	m.wg.Go(func() {
		err := m.run(p, v, commit, dir)
		// The commit comes from a request: a log line gets it, and the error that can hold it, cleaned.
		if err != nil {
			m.Log.Error("render failed", "project", p.Name, "commit", logtext.Clean(commit), "error", logtext.Clean(err.Error()))
		} else {
			m.Log.Info("render done", "project", p.Name, "commit", logtext.Clean(commit))
		}
		m.mu.Lock()
		j.done, j.err = true, err
		if err == nil {
			delete(m.jobs, dir)
		}
		m.mu.Unlock()
	})
	return m.state(dir, commit), nil
}

// Image gives the path of an image of a ready render, and its Content-Type. Only a file of the manifest with an
// image extension is served.
func (m *Manager) Image(ctx context.Context, p gateway.Project, commit, name string) (string, string, error) {
	v, err := m.check(ctx, p, commit)
	if err != nil {
		return "", "", err
	}
	dir := m.dir(p, v, commit)
	man, err := readManifest(dir)
	ctype := Types[strings.ToLower(path.Ext(name))]
	if _, listed := man.Files[name]; err != nil || !listed || ctype == "" {
		return "", "", fmt.Errorf("%w: no image %q in the render of %s", ErrNotFound, name, commit)
	}
	return filepath.Join(dir, filepath.FromSlash(name)), ctype, nil
}

// run makes one render: it waits for a slot, writes the work tree, runs the builder, checks its output and renames
// it into place. It does not use the context of the request that started it: a client that goes away must not stop
// it.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached render; nolintlint sees no issue here.
func (m *Manager) run(p gateway.Project, v *gateway.ViewConfig, commit, dir string) error {
	m.slots <- struct{}{}
	defer func() { <-m.slots }()
	id := strings.ToUpper(rand.Text())
	work := build.Dir(gateway.ProjectDir(m.cfg.StateDir, p.Name), id)
	src, out := filepath.Join(work, "src"), filepath.Join(work, "out")
	for _, d := range []string{src, out} {
		if err := os.MkdirAll(d, 0o770); err != nil { //nolint:gosec // G301: the build's user writes it through the group.
			return err
		}
	}
	defer func() { _ = os.RemoveAll(work) }()
	ctx, cancel := context.WithTimeout(m.ctx, time.Duration(v.Timeout))
	defer cancel()
	if err := m.checkout(ctx, p, commit, work, src); err != nil {
		return err
	}
	repl := strings.NewReplacer("{src}", src, "{out}", out, "{commit}", commit)
	cmd := make([]string, len(v.Command))
	for i, a := range v.Command {
		cmd[i] = repl.Replace(a)
	}
	env := make([]string, 0, len(v.Env))
	for k, val := range v.Env {
		env = append(env, k+"="+repl.Replace(val))
	}
	if err := build.Exec(ctx, m.cfg, p, id, work, cmd, env); err != nil {
		return err
	}
	files, total, err := build.Files(out, v.MaxBytes)
	if err != nil {
		return err
	}
	man := Manifest{Commit: commit, Version: v.Version, Built: m.Now().UTC(), Files: files, Bytes: total}
	b, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, ManifestFile), append(b, '\n'), 0o640); err != nil { //nolint:gosec // G306: the gateway's group reads it.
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

// checkout writes the tree of a commit to src, through an index of the build's own. Symbolic links become plain
// files that hold the link's target.
func (m *Manager) checkout(ctx context.Context, p gateway.Project, commit, work, src string) error {
	g := m.git.Repo(m.Cache(p), src)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(work, "index")}
	if _, err := g.RunEnv(ctx, work, env, "read-tree", commit); err != nil {
		return fmt.Errorf("render: read the tree of %s: %w", commit, err)
	}
	if _, err := g.RunEnv(ctx, work, env, "-c", "core.symlinks=false", "checkout-index", "--all", "--force"); err != nil {
		return fmt.Errorf("render: write the tree of %s: %w", commit, err)
	}
	return os.Remove(filepath.Join(work, "index"))
}
