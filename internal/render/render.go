// Package render makes the images of a project's commit, such as board renders, for the portal's render views
// (docs/design.md, section 12.6). The kind's render command runs as a build (package build) on the work tree at the
// commit. Its images are kept by commit and tool version in <project>/renders/, so one commit renders once.
//
// The work tree comes from the project's bare cache, through a private index. The render never changes the cache.
// Git writes symbolic links in the tree as plain files, so the builder cannot read a file outside it through one.
package render

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/build"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/runner"
)

// The states of a render.
const (
	StateNone     = build.StateNone
	StateBuilding = build.StateBuilding
	StateReady    = build.StateReady
	StateFailed   = build.StateFailed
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
const ManifestFile = build.ManifestFile

// Types gives the Content-Type of each image file that a render view shows, by extension.
var Types = map[string]string{
	".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
}

// ErrNotFound says that the project, the commit or the image does not exist, or the kind has no render view.
var ErrNotFound = errors.New("not found")

// commitID is a full object id.
var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// maxRenders is how many renders run at once on one gateway.
const maxRenders = 2

// Manager makes and finds the renders of every project of a gateway.
type Manager struct {
	*build.Builder
	cfg *gateway.Config
	git gitx.Git
	run gateway.BuildRunner
}

// New gives the manager of a gateway config. git reads the projects' caches. run runs the renders on the runner, or
// is nil.
func New(cfg *gateway.Config, git gitx.Git, run gateway.BuildRunner) *Manager {
	return &Manager{Builder: build.NewBuilder(cfg, maxRenders), cfg: cfg, git: git, run: run}
}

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
	return render(commit, m.State(m.dir(p, v, commit))), nil
}

func render(commit string, st build.State) Render {
	r := Render{Commit: commit, State: st.State, Bytes: st.Bytes, Built: st.Built, Started: st.Started, Error: st.Error}
	for name := range st.Files {
		if Types[strings.ToLower(path.Ext(name))] != "" {
			r.Images = append(r.Images, name)
		}
	}
	slices.Sort(r.Images)
	return r
}

// Start starts the render of a commit, unless it is ready or running. It does not wait for the render.
func (m *Manager) Start(ctx context.Context, p gateway.Project, commit string) (Render, error) {
	v, err := m.check(ctx, p, commit)
	if err != nil {
		return Render{}, err
	}
	// The commit comes from a request: a log line gets it cleaned.
	st := m.Builder.Start(m.dir(p, v, commit), build.Job{
		Project: p, Timeout: time.Duration(v.Timeout), MaxBytes: v.MaxBytes,
		Builder: runner.BuilderView, Command: v.Command, Env: v.Env, Vars: map[string]string{runner.VarCommit: commit},
		Prepare: func(ctx context.Context, work string) error {
			return m.checkout(ctx, p, commit, work, filepath.Join(work, "src"))
		},
		Manifest: func(files map[string]string, bytes int64, built time.Time) any {
			return Manifest{Commit: commit, Version: v.Version, Built: built, Files: files, Bytes: bytes}
		},
		Log:    []any{"project", p.Name, "commit", logtext.Clean(commit)},
		Runner: m.run,
	})
	return render(commit, st), nil
}

// Image gives the path of an image of a ready render, and its Content-Type. Only a file of the manifest with an
// image extension is served.
func (m *Manager) Image(ctx context.Context, p gateway.Project, commit, name string) (string, string, error) {
	v, err := m.check(ctx, p, commit)
	if err != nil {
		return "", "", err
	}
	dir := m.dir(p, v, commit)
	st := m.State(dir)
	ctype := Types[strings.ToLower(path.Ext(name))]
	if _, listed := st.Files[name]; st.State != StateReady || !listed || ctype == "" {
		return "", "", fmt.Errorf("%w: no image %q in the render of %s", ErrNotFound, name, commit)
	}
	return filepath.Join(dir, filepath.FromSlash(name)), ctype, nil
}

// checkout writes the tree of a commit to src, through an index of the build's own. Symbolic links become plain
// files that hold the link's target.
func (m *Manager) checkout(ctx context.Context, p gateway.Project, commit, work, src string) error {
	if err := os.MkdirAll(src, 0o770); err != nil { //nolint:gosec // G301: the build's user reads it through the group.
		return err
	}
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
