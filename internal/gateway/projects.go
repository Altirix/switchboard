package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/names"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// DefaultBaseBranch is a project's base branch when it names none.
const DefaultBaseBranch = "main"

// Project is one project. It is user data, kept in projects.json in the state folder, not in Nix (docs/design.md,
// section 14b). A kind without projects has one implicit project with the kind's name.
type Project struct {
	// ID is made with the project and never used again, so that a new project with the name of a removed one is
	// not taken for it, for example by the relay's deploy keys.
	ID   string `json:"id,omitempty"`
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
	case cfg.runsOf(cfg.Kinds[p.Kind]) == "":
		return fmt.Errorf("project %s: memory per session needs the runner", p.Name)
	}
	// The runner says its cap when it connects: checkCap holds it then. spawnLimits keeps each session under it.
	return nil
}

// checkCap refuses a memory per session over the cap that the kind's runner said when it last connected. Before the
// runner connects, the gateway does not know the cap: spawnLimits keeps each session under it.
func (s *Server) checkCap(p Project) error {
	c, ok := s.capOf(p.Kind)
	if p.MemoryMax <= 0 || !ok {
		return nil
	}
	if err := c.Allows(runner.Limits{MemoryMax: p.MemoryMax}); err != nil {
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

// projectDocs holds the projects of kinds with projects, by name.
var projectDocs state.Coll[Project] = state.ProjectScope + "info"

// projectsPath is the readable list of the projects that the gateway writes after each change, for backups
// (docs/design.md, section 14b). The store is the truth. A state folder with an empty store and this file, such as
// one of an older version or a restore, takes its projects from it.
func projectsPath(stateDir string) string { return filepath.Join(stateDir, "projects.json") }

// projectsFile is the format of projects.json.
type projectsFile struct {
	Version  int       `json:"version"`
	Projects []Project `json:"projects"`
}

// loadProjects reads the projects. When the store has none, it takes them from projects.json.
func loadProjects(ctx context.Context, st *state.Store, stateDir string) ([]Project, error) {
	all, err := projectDocs.ReadAll(ctx, st, "")
	if err != nil || len(all) > 0 {
		return slices.SortedFunc(maps.Values(all), byName), err
	}
	b, err := readStateFile(stateDir, "projects.json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var f projectsFile
	if err == nil {
		err = decodeV1(b, "projects", &f)
	}
	if err != nil {
		return nil, fmt.Errorf("projects: %w", err)
	}
	err = st.Update(ctx, func(tx *state.Tx) error {
		for i := range f.Projects {
			f.Projects[i].ID = cmp.Or(f.Projects[i].ID, newProjectID())
			if err := projectDocs.Put(tx, f.Projects[i].Name, f.Projects[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return f.Projects, err
}

// readStateFile reads a file in the state folder through an os.Root, so that a link cannot lead out of it.
func readStateFile(stateDir, name string) ([]byte, error) {
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(name)
}

// writeProjectsFile writes projects.json from the projects of kinds with projects. The store has the change
// already, so a failure is only logged.
func (s *Server) writeProjectsFile() {
	s.projectsFile.Lock() // The last writer has the newest projects.
	defer s.projectsFile.Unlock()
	f := projectsFile{Version: 1, Projects: slices.DeleteFunc(s.Projects(), func(p Project) bool { return !s.kinds[p.Kind].Projects })}
	b, err := json.MarshalIndent(f, "", "  ")
	if err == nil {
		err = guard.WriteFile(projectsPath(s.cfg.StateDir), append(b, '\n'))
	}
	if err != nil {
		s.opt.Log.Error("cannot write projects.json", "error", err.Error())
	}
}

// decodeV1 reads an old state file of version 1 into v.
func decodeV1(b []byte, what string, v any) error {
	var head struct {
		Version int `json:"version"`
	}
	if err := errors.Join(json.Unmarshal(b, &head), json.Unmarshal(b, v)); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if head.Version != 1 {
		return fmt.Errorf("%s: version %d is not known", what, head.Version)
	}
	return nil
}

// newProjectID makes the ID of a new project: 26 characters of a-z and 2-7, so that it is also a valid file name.
func newProjectID() string { return strings.ToLower(rand.Text()) }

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
	if err := errors.Join(p.complete(&s.cfg), s.checkCap(p)); err != nil {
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

// AddProject adds a project and saves it. The project is live at once (docs/design.md, section 14b). A project of a
// kind that uses the relay gets a sync from its remote.
func (s *Server) AddProject(ctx context.Context, p Project) (Project, error) {
	p.Added, p.ID = s.opt.Now().UTC().Truncate(time.Second), newProjectID()
	added, err := s.addProject(p)
	if err != nil {
		return Project{}, err
	}
	err = s.opt.State.Update(ctx, func(tx *state.Tx) error {
		if err := projectDocs.Put(tx, added.Name, added); err != nil {
			return err
		}
		return s.enqueue(tx, added, relayapi.CommandSync, "")
	})
	if err != nil {
		s.mu.Lock()
		delete(s.projects, p.Name)
		s.mu.Unlock()
		return Project{}, err
	}
	s.writeProjectsFile()
	s.Emit(Event{Type: EventProjectAdded, Project: added.Name})
	return added, nil
}

// ErrProjectBusy is returned when a project to remove has sessions.
var ErrProjectBusy = errors.New("the project has sessions: end them first")

// RemoveProject removes a project of a kind with projects, with what the store keeps of it. Its folder stays in the
// state folder. Its commands for the relay go too. The relay deletes its deploy key at its next look at the projects.
func (s *Server) RemoveProject(ctx context.Context, name string) error {
	if err := s.dropProject(ctx, name); err != nil {
		return fmt.Errorf("project %s: %w", name, err)
	}
	s.writeProjectsFile()
	return nil
}

// dropProject removes a project from the store and the table. It holds s.mu, so no session of it starts meanwhile.
func (s *Server) dropProject(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.projects[name]
	if p == nil || !p.kind.Projects {
		return errors.New("not found")
	}
	if live, _ := s.countIn(name); live > 0 {
		return ErrProjectBusy
	}
	// The capabilities' state goes with it.
	if err := s.opt.State.Update(ctx, func(tx *state.Tx) error { return tx.DropProject(name) }); err != nil {
		return err
	}
	delete(s.projects, name)
	delete(s.drainingProjects, name)
	return nil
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

// Project gives a project by its name.
func (s *Server) Project(name string) (Project, bool) {
	if p := s.project(name); p != nil {
		return p.Project, true
	}
	return Project{}, false
}

func (s *Server) project(name string) *project {
	return locked(&s.mu, func() *project { return s.projects[name] })
}
