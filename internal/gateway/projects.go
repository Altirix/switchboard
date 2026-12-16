package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/gate"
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
}

// ErrProjectExists is returned when a project or kind already has the name.
var ErrProjectExists = errors.New("a project or a kind already has this name")

// complete checks a project against its kind and fills in the defaults. A project may never widen what the kind
// allows (docs/design.md, section 14a, rule 4).
func (p *Project) complete(cfg *Config) error {
	if !ValidName(p.Name) {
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
	if p.MaxSessions <= 0 || p.MaxSessions > k.MaxSessions {
		p.MaxSessions = k.MaxSessions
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
	b, err := os.ReadFile(projectsPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("projects: %w", err)
	}
	var f projectsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("projects: %w", err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("projects: version %d is not known", f.Version)
	}
	return f.Projects, nil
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
