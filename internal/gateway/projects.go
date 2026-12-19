package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/names"
	"github.com/Altirix/switchboard/internal/runner"
)

// DefaultBaseBranch is a project's base branch when it names none.
const DefaultBaseBranch = "main"

// Project is one project. It is user data, kept in projects.json in the state folder, not in Nix (docs/design.md,
// section 14b). A kind without projects has one implicit project with the kind's name.
type Project struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Repo is the remote that the relay pushes to and fetches from, such as git@github.com:owner/repo.git.
	Repo string `json:"repo,omitempty"`
	// BaseBranch is the branch that new session branches start from.
	BaseBranch string `json:"baseBranch,omitempty"`
	// Protected lists more branches that no session may push. The base branch is always protected.
	Protected []string `json:"protected,omitempty"`
	// MaxSessions may lower the kind's limit, never raise it.
	MaxSessions int `json:"maxSessions,omitempty"`
	// Added is when the owner added the project. The gateway sets it; a project from before 0.5 has none.
	Added time.Time `json:"added,omitzero"`
	// MemoryMax, in bytes, may lower the memory of each unit of a session below the kind's limit, never raise it
	// over the cap that Nix sets. 0 takes the kind's limit. It needs the runner.
	MemoryMax int64 `json:"memoryMax,omitempty"`
}

// ErrProjectExists is returned when a project or kind already has the name.
var ErrProjectExists = errors.New("a project or a kind already has this name")

// complete checks a project against its kind and fills in the defaults. A project may never widen what the kind
// allows (docs/design.md, section 14a, rule 4).
func (p *Project) complete(cfg *Config) error {
	if !names.Valid(p.Name) {
		return fmt.Errorf("project name %q: use 1 to 63 of a-z, 0-9 and -, starting with a letter or digit", p.Name)
	}
	k, ok := cfg.Kinds[p.Kind]
	if !ok {
		return fmt.Errorf("project %s: kind %q is not in the config", p.Name, p.Kind)
	}
	if !k.Projects {
		return fmt.Errorf("project %s: kind %s does not have projects", p.Name, p.Kind)
	}
	if p.BaseBranch == "" {
		p.BaseBranch = DefaultBaseBranch
	}
	for _, b := range append([]string{p.BaseBranch}, p.Protected...) {
		if !gate.ValidBranch(b) {
			return fmt.Errorf("project %s: branch name %q is not valid", p.Name, b)
		}
	}
	if strings.ContainsAny(p.Repo, "\x00\n") {
		return fmt.Errorf("project %s: repo has a control character", p.Name)
	}
	if p.Repo != "" {
		// A local repo in the state folder would let this project fetch the cache of another one.
		if err := gitx.CheckRepo(p.Repo, cfg.StateDir); err != nil {
			return fmt.Errorf("project %s: %w", p.Name, err)
		}
	}
	if p.MaxSessions <= 0 || p.MaxSessions > k.MaxSessions {
		p.MaxSessions = k.MaxSessions
	}
	return p.checkMemory(cfg)
}

// checkMemory refuses a memory per session that is negative, that has no runner to apply it, or that is over the
// kind's cap. A remote kind's cap is known only when its runner connects, so the config check leaves it to the start.
func (p *Project) checkMemory(cfg *Config) error {
	switch {
	case p.MemoryMax < 0:
		return fmt.Errorf("project %s: memory per session %d is below 0", p.Name, p.MemoryMax)
	case p.MemoryMax == 0:
		return nil
	case cfg.Kinds[p.Kind].runner != "":
		// A remote runner says its cap when it connects. spawnLimits keeps each session under it.
		return nil
	case cfg.Runner == nil:
		return fmt.Errorf("project %s: memory per session needs the runner", p.Name)
	}
	if err := cfg.Runner.caps[p.Kind].Allows(runner.Limits{MemoryMax: p.MemoryMax}); err != nil {
		return fmt.Errorf("project %s: memory per session: %w", p.Name, err)
	}
	return nil
}

// ProtectedBranches gives the branches that no session may push: the base branch and the listed ones.
func (p *Project) ProtectedBranches() []string {
	out := append([]string{p.BaseBranch}, p.Protected...)
	slices.Sort(out)
	return slices.Compact(out)
}

type projectsFile struct {
	Version  int       `json:"version"`
	Projects []Project `json:"projects"`
}

func projectsPath(stateDir string) string { return filepath.Join(stateDir, "projects.json") }

// loadProjects reads projects.json. A missing file means no projects.
func loadProjects(stateDir string) ([]Project, error) {
	var f projectsFile
	err := readStateFile(projectsPath(stateDir), "projects", &f)
	return f.Projects, err
}

// readStateFile reads a JSON file of the state folder, of version 1, into v. A missing file leaves v as it is.
func readStateFile(path, what string, v any) error {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is in the config's state folder.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var head struct {
		Version int `json:"version"`
	}
	if err == nil {
		err = errors.Join(json.Unmarshal(b, &head), json.Unmarshal(b, v))
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if head.Version != 1 {
		return fmt.Errorf("%s: version %d is not known", what, head.Version)
	}
	return nil
}

// saveProjects writes projects.json in one step: a crash leaves the old file or the new one, never a part.
func saveProjects(stateDir string, projects []Project) error {
	sorted := slices.Clone(projects)
	slices.SortFunc(sorted, byName)
	return writeJSONFile(projectsPath(stateDir), projectsFile{Version: 1, Projects: sorted})
}

// writeJSONFile writes v as indented JSON with WriteFileAtomic.
func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(b, '\n'))
}

// WriteFileAtomic writes a file through a temporary file, a sync and a rename.
func WriteFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := writeSyncRename(f, b, path); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func writeSyncRename(f *os.File, b []byte, path string) error {
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func byName(a, b Project) int { return strings.Compare(a.Name, b.Name) }

type project struct {
	Project
	kind *kindState
}

func (p *project) dir(stateDir string) string { return ProjectDir(stateDir, p.Name) }

// ProjectDir is the folder of a project's state.
func ProjectDir(stateDir, project string) string { return filepath.Join(stateDir, "projects", project) }

// addProject checks a project and adds it to the table, without saving.
func (s *Server) addProject(p Project) (Project, error) {
	if err := p.complete(&s.cfg); err != nil {
		return Project{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.projects[p.Name]; ok {
		return Project{}, fmt.Errorf("project %s: %w", p.Name, ErrProjectExists)
	}
	s.projects[p.Name] = &project{Project: p, kind: s.kinds[p.Kind]}
	return p, nil
}

// AddProject adds a project and saves projects.json. The project is live at once (docs/design.md, section 14b).
func (s *Server) AddProject(p Project) (Project, error) {
	p.Added = s.opt.Now().UTC().Truncate(time.Second)
	added, err := s.addProject(p)
	if err != nil {
		return Project{}, err
	}
	if err := s.saveProjects(); err != nil {
		s.mu.Lock()
		delete(s.projects, p.Name)
		s.mu.Unlock()
		return Project{}, err
	}
	s.Emit(Event{Type: EventProjectAdded, Project: added.Name})
	return added, nil
}

// ErrProjectBusy is returned when a project to remove has sessions.
var ErrProjectBusy = errors.New("the project has sessions: end them first")

// RemoveProject removes a project of a kind with projects. Its folder stays in the state folder.
func (s *Server) RemoveProject(name string) error {
	s.mu.Lock()
	p := s.projects[name]
	if p == nil || !p.kind.Projects {
		s.mu.Unlock()
		return fmt.Errorf("project %s: not found", name)
	}
	if s.liveIn(name) {
		s.mu.Unlock()
		return fmt.Errorf("project %s: %w", name, ErrProjectBusy)
	}
	delete(s.projects, name)
	delete(s.drainingProjects, name)
	s.mu.Unlock()
	if err := s.saveProjects(); err != nil {
		s.mu.Lock()
		s.projects[name] = p
		s.mu.Unlock()
		return err
	}
	s.forgetDeployKey(p.Name)
	s.relays.forget(p.Name)
	if err := s.scopes.forget(p.Name); err != nil {
		s.opt.Log.Error("scopes of a removed project", "project", logtext.Clean(p.Name), "error", logtext.Clean(err.Error()))
	}
	if p.kind.Has("relay") {
		s.Emit(Event{Type: EventProjectRemoved, Project: p.Name})
	}
	return nil
}

// liveIn reports whether a live session of the project is in the table. It needs s.mu. It compares names, not
// pointers: a session keeps the project as it was when the session started, and an edit puts a new one in the table.
func (s *Server) liveIn(project string) bool {
	for _, sess := range s.sessions {
		if sess.project.Name == project {
			return true
		}
	}
	return false
}

// Projects gives every project, sorted by name.
func (s *Server) Projects() []Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Project, 0, len(s.projects))
	for _, p := range s.projects {
		out = append(out, p.Project)
	}
	slices.SortFunc(out, byName)
	return out
}

func (s *Server) saveProjects() error {
	var stored []Project
	for _, p := range s.Projects() {
		if s.kinds[p.Kind].Projects {
			stored = append(stored, p)
		}
	}
	if err := os.MkdirAll(s.cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("projects: %w", err)
	}
	return saveProjects(s.cfg.StateDir, stored)
}

func (s *Server) project(name string) *project {
	return locked(&s.mu, func() *project { return s.projects[name] })
}
