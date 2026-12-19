package build

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// The states of an output.
const (
	StateNone     = "none"
	StateBuilding = "building"
	StateReady    = "ready"
	StateFailed   = "failed"
)

// ManifestFile is the name of an output's manifest.
const ManifestFile = "manifest.json"

// State is the state of one output folder.
type State struct {
	State string
	// Files maps each file of a ready output to its sha256, by its slash path.
	Files   map[string]string
	Bytes   int64
	Built   time.Time
	Started time.Time
	Error   string
}

// Job is one build of an output. The command runs in a build folder of the project, and writes to {out}. The builder
// then checks the files and renames {out} to the output's folder.
type Job struct {
	Project  gateway.Project
	Timeout  time.Duration
	MaxBytes int64
	// Builder names the builder for the runner: runner.BuilderCache or runner.BuilderView. Command and Env are the
	// builder of the gateway's config, which runs without the runner.
	Builder string
	Command []string
	Env     map[string]string
	// Vars fill the templates of the command and the env, such as runner.VarCommit for {commit}. The build's folder
	// fills {out} and {src}.
	Vars map[string]string
	// Prepare runs before the command, such as to write a work tree. It may be nil.
	Prepare func(ctx context.Context, work string) error
	// Manifest gives the manifest.json of the output. It must have the files, bytes and built time under the names
	// of State.
	Manifest func(files map[string]string, bytes int64, built time.Time) any
	// Log names the output in the log, as key and value pairs.
	Log []any
}

// job is a build that runs or failed, by output folder.
type job struct {
	started time.Time
	done    bool
	err     error
}

// Builder makes outputs that are built once, such as the analysis cache of a sample and the render of a commit
// (docs/design.md, sections 10.4 and 12.6). An output is a folder with a manifest.json. A failed build stays failed
// until a new start.
type Builder struct {
	cfg *gateway.Config
	// runner runs a build on the runner, or is nil: the builds then run as the gateway's child processes.
	runner gateway.BuildRunner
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

// NewBuilder makes a builder that runs at most slots builds at once, through run when it is not nil.
func NewBuilder(cfg *gateway.Config, slots int, run gateway.BuildRunner) *Builder {
	return &Builder{
		cfg: cfg, runner: run, Log: slog.New(slog.DiscardHandler), Now: time.Now, ctx: context.Background(),
		slots: make(chan struct{}, slots), jobs: map[string]*job{},
	}
}

// Wait returns when no build runs.
func (b *Builder) Wait() { b.wg.Wait() }

// State gives the state of an output folder.
func (b *Builder) State(dir string) State {
	var man struct {
		Files map[string]string `json:"files"`
		Bytes int64             `json:"bytes"`
		Built time.Time         `json:"built"`
	}
	if raw, err := os.ReadFile(filepath.Join(dir, ManifestFile)); err == nil && json.Unmarshal(raw, &man) == nil { //nolint:gosec // G304: the path is in the state folder.
		return State{State: StateReady, Files: man.Files, Bytes: man.Bytes, Built: man.Built}
	}
	st := State{State: StateNone}
	b.mu.Lock()
	defer b.mu.Unlock()
	if j := b.jobs[dir]; j != nil {
		st.Started = j.started
		switch {
		case !j.done:
			st.State = StateBuilding
		case j.err != nil:
			st.State, st.Error = StateFailed, j.err.Error()
		}
	}
	return st
}

// Start starts the build of an output, unless it is ready or building. It does not wait for the build.
func (b *Builder) Start(dir string, j Job) State {
	if st := b.State(dir); st.State == StateReady || st.State == StateBuilding {
		return st
	}
	b.mu.Lock()
	if old := b.jobs[dir]; old != nil && !old.done {
		b.mu.Unlock()
		return b.State(dir)
	}
	running := &job{started: b.Now().UTC()}
	b.jobs[dir] = running
	b.mu.Unlock()
	b.wg.Go(func() {
		err := b.run(dir, j)
		if err != nil {
			b.Log.Error("build failed", append(j.Log, "error", err.Error())...)
		} else {
			b.Log.Info("build done", j.Log...)
		}
		b.mu.Lock()
		running.done, running.err = true, err
		if err == nil {
			delete(b.jobs, dir)
		}
		b.mu.Unlock()
	})
	return b.State(dir)
}

// ErrBuilding refuses to purge an output while it builds.
var ErrBuilding = errors.New("this output is building: wait for the build to end")

// Purge deletes an output, so the next start builds it again. A reader never sees half of it: it moves aside first.
func (b *Builder) Purge(dir string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if j := b.jobs[dir]; j != nil && !j.done {
		return ErrBuilding
	}
	delete(b.jobs, dir)
	return replace(dir, "")
}

// run builds one output: it waits for a slot, prepares the folder, runs the builder, checks its output and renames
// it into place. It does not use the context of the request that started the build: a client that goes away must not
// stop it.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached build; nolintlint sees no issue here.
func (b *Builder) run(dir string, j Job) error {
	b.slots <- struct{}{}
	defer func() { <-b.slots }()
	id := strings.ToUpper(rand.Text())
	work := Dir(gateway.ProjectDir(b.cfg.StateDir, j.Project.Name), id)
	out := filepath.Join(work, "out")
	if err := os.MkdirAll(out, 0o770); err != nil { //nolint:gosec // G301: the build's user writes it through the group.
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	ctx, cancel := context.WithTimeout(b.ctx, j.Timeout)
	defer cancel()
	if j.Prepare != nil {
		if err := j.Prepare(ctx, work); err != nil {
			return err
		}
	}
	if err := Exec(ctx, b.runner, &j, id, work); err != nil {
		return err
	}
	files, total, err := Files(out, j.MaxBytes)
	if err != nil {
		return err
	}
	man, err := json.MarshalIndent(j.Manifest(files, total, b.Now().UTC()), "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, ManifestFile), append(man, '\n'), 0o640); err != nil { //nolint:gosec // G306: sessions read it through the group.
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return err
	}
	return replace(dir, out)
}

// replace puts the folder from in the place of dir, or only removes dir when from is empty. The old folder moves
// aside first, so a reader sees the old output whole, or none.
func replace(dir, from string) error {
	old := dir + ".old-" + strings.ToLower(rand.Text())
	if err := os.Rename(dir, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if from != "" {
		if err := os.Rename(from, dir); err != nil {
			return errors.Join(err, os.Rename(old, dir))
		}
	}
	return os.RemoveAll(old)
}
