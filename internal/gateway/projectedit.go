package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// This file is the owner's change of a project after it was added (docs/design.md, section 14b). The name and the
// kind never change. The repo and the base branch change only when the project has no session, live or parked. The
// protected branches and the session limit change at once.

// ProjectChange is an owner's change of a project. A nil field keeps its value.
type ProjectChange struct {
	Repo       *string   `json:"repo,omitempty"`
	BaseBranch *string   `json:"baseBranch,omitempty"`
	Protected  *[]string `json:"protected,omitempty"`
	// MaxSessions of 0 gives the kind's limit, as for a new project.
	MaxSessions *int `json:"maxSessions,omitempty"`
	// MemoryMax of 0 gives the kind's limit, as for a new project.
	MemoryMax *int64 `json:"memoryMax,omitempty"`
}

// The fields of a project that a change can name, in the order that the event and the audit list them.
const (
	FieldRepo        = "repo"
	FieldBaseBranch  = "baseBranch"
	FieldProtected   = "protected"
	FieldMaxSessions = "maxSessions"
	FieldMemoryMax   = "memoryMax"
)

// apply gives p with the change.
func (c ProjectChange) apply(p Project) Project {
	if c.Repo != nil {
		p.Repo = *c.Repo
	}
	if c.BaseBranch != nil {
		p.BaseBranch = *c.BaseBranch
	}
	if c.Protected != nil {
		p.Protected = slices.Clone(*c.Protected)
	}
	if c.MaxSessions != nil {
		p.MaxSessions = *c.MaxSessions
	}
	if c.MemoryMax != nil {
		p.MemoryMax = *c.MemoryMax
	}
	return p
}

// changedFields names the fields where a and b differ.
func changedFields(a, b Project) []string {
	var out []string
	if a.Repo != b.Repo {
		out = append(out, FieldRepo)
	}
	if a.BaseBranch != b.BaseBranch {
		out = append(out, FieldBaseBranch)
	}
	if !slices.Equal(a.ProtectedBranches(), b.ProtectedBranches()) {
		out = append(out, FieldProtected)
	}
	if a.MaxSessions != b.MaxSessions {
		out = append(out, FieldMaxSessions)
	}
	if a.MemoryMax != b.MemoryMax {
		out = append(out, FieldMemoryMax)
	}
	return out
}

// ErrNoProjectToEdit says that no project of a kind with projects has the name. A kind's own project is in the
// config, so the portal cannot change it.
var ErrNoProjectToEdit = errors.New("no project of a kind with projects has this name")

// ErrProjectChanged says that another change or a removal of the project came first. Read the project and try again.
var ErrProjectChanged = errors.New("another change of the project came first; try again")

// UpdateProject changes a project and saves projects.json. It gives the project as it is now and the names of the
// fields that changed. A change of nothing saves nothing.
//
// A new repo or base branch needs a project with no session, live or parked: a session works on a clone of the
// cache, and its end step pushes to the remote. A new repo also moves the project's cache aside, so that no branch
// of the old remote reaches the new one. The relay fills a new cache from the new remote.
//
// New protected branches and a new session limit apply at once. The relay's gate reads the protected branches for
// each push, and admission reads the limit for each new session. A live session keeps the project as it was when it
// started, for its own checks of branch names.
func (s *Server) UpdateProject(name string, c ProjectChange) (Project, []string, error) {
	old := s.project(name)
	if old == nil || !old.kind.Projects {
		return Project{}, nil, fmt.Errorf("project %s: %w", name, ErrNoProjectToEdit)
	}
	next := c.apply(old.Project)
	if err := next.complete(&s.cfg); err != nil {
		return Project{}, nil, err
	}
	changed := changedFields(old.Project, next)
	if len(changed) == 0 {
		return next, nil, nil
	}
	swapped := &project{Project: next, kind: old.kind}
	if err := s.swapProject(old, swapped); err != nil {
		return Project{}, nil, err
	}
	if err := s.saveProjects(); err != nil {
		s.mu.Lock()
		if s.projects[name] == swapped {
			s.projects[name] = old
		}
		s.mu.Unlock()
		return Project{}, nil, err
	}
	s.Emit(Event{Type: EventProjectUpdated, Project: next.Name, Detail: strings.Join(changed, ",")})
	return next, changed, nil
}

// swapProject puts next in the table in place of old. When the remote or the base branch changes, it first checks
// that the project has no session, and moves the cache aside for a new remote. The check and the swap hold s.mu,
// so no session starts between them: admission gives a new session the project that is in the table.
func (s *Server) swapProject(old, next *project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.projects[old.Name] != old {
		return fmt.Errorf("project %s: %w", old.Name, ErrProjectChanged)
	}
	if next.Repo != old.Repo || next.BaseBranch != old.BaseBranch {
		if s.liveIn(old.Name) || s.parkedIn(old.Name) {
			return fmt.Errorf("project %s: %w; a new repo or base branch waits until no session is live or parked", old.Name, ErrProjectBusy)
		}
	}
	if next.Repo != old.Repo {
		if err := s.retireCache(old.Name); err != nil {
			return err
		}
	}
	s.projects[old.Name] = next
	return nil
}

// parkedIn reports whether a parked session of the project waits. It needs s.mu.
func (s *Server) parkedIn(project string) bool {
	for _, info := range s.parked {
		if info.Project == project {
			return true
		}
	}
	return false
}

// RetiredCachePrefix starts the name of a cache that a new repo moved aside, in the project's folder.
const RetiredCachePrefix = "cache.git.replaced-"

// retireCache moves the project's cache to a new folder beside it. The cache can hold session branches that never
// reached the old remote, so the gateway deletes nothing: the owner deletes the folder when it is no longer needed.
// A project with no cache has nothing to move.
func (s *Server) retireCache(project string) error {
	dir := ProjectDir(s.cfg.StateDir, project)
	cache := cacheDir(s.cfg.StateDir, project)
	if _, err := os.Stat(cache); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// A random name keeps each move apart. A rename never replaces a folder that is there.
	to := filepath.Join(dir, RetiredCachePrefix+strings.ToLower(rand.Text()))
	if err := os.Rename(cache, to); err != nil {
		return fmt.Errorf("project %s: cannot move the cache of the old repo aside: %w", project, err)
	}
	s.opt.Log.Info("moved the cache of the old repo aside", "project", project, "to", filepath.Base(to))
	return nil
}

// cacheDir is the project's bare cache. The workspace capability names the same folder.
func cacheDir(stateDir, project string) string {
	return filepath.Join(ProjectDir(stateDir, project), "cache.git")
}

// HeaderRemote names the remote that the relay synced from, in each git request to a project's cache. The gateway
// refuses a push to the cache from another remote: it comes from a sync that started before the owner changed the
// project's repo.
const HeaderRemote = "X-Switchboard-Remote"

// RemoteID is the value of HeaderRemote for a repo. It is a hash, so the header never holds the URL's own text.
func RemoteID(repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return hex.EncodeToString(sum[:])
}
