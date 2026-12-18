package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"github.com/Altirix/switchboard/internal/runner"
)

// This file is the limits of each kind's units, which the owner sets in the portal below the cap that Nix sets
// (docs/design.md, section 6.5). They are user data, kept in limits.json in the state folder.

var (
	// ErrNoKind is a kind that the config does not have.
	ErrNoKind = errors.New("no such kind")
	// ErrNoRunner refuses limits on a gateway without the runner: only a runner unit has limits.
	ErrNoRunner = errors.New("the gateway has no runner: only a runner unit has limits")
)

// RunnerCap is the cap of a kind's units, as systemd writes it, such as "2G" and "512". The runner holds the same
// cap and refuses a spawn above it, so the gateway's copy is for checks and pages only.
type RunnerCap struct {
	MemoryMax string `json:"memoryMax,omitempty"`
	TasksMax  string `json:"tasksMax,omitempty"`
}

// KindLimits are the limits of a kind's units: the cap from Nix, and the lower limits that the owner set.
type KindLimits struct {
	Cap runner.Limits `json:"cap"`
	Set runner.Limits `json:"set"`
}

// Applied gives the limits that a new unit gets: each limit the owner set, or the cap where the owner set none.
// A limit above the cap, after Nix lowered the cap, gives way to the cap.
func (k KindLimits) Applied() runner.Limits {
	return k.Cap.Apply(k.allowed())
}

// allowed gives the limits that the owner set and the cap allows.
func (k KindLimits) allowed() runner.Limits {
	l := k.Set
	if k.Cap.Allows(runner.Limits{MemoryMax: l.MemoryMax}) != nil {
		l.MemoryMax = 0
	}
	if k.Cap.Allows(runner.Limits{TasksMax: l.TasksMax}) != nil {
		l.TasksMax = 0
	}
	return l
}

// limitBook holds the limits that the owner set, by kind.
type limitBook struct {
	path string
	mu   sync.Mutex
	set  map[string]runner.Limits
}

type limitsFile struct {
	Version int                      `json:"version"`
	Kinds   map[string]runner.Limits `json:"kinds"`
}

// loadLimits reads limits.json. A missing file means no limits. A kind that the config no longer has is kept, so
// its limits come back with it.
func loadLimits(stateDir string) (*limitBook, error) {
	b := &limitBook{path: filepath.Join(stateDir, "limits.json"), set: map[string]runner.Limits{}}
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	var f limitsFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("limits: version %d is not known", f.Version)
	}
	for kind, l := range f.Kinds {
		b.set[kind] = l
	}
	return b, nil
}

// capOf gives the cap of a kind's units: from the runner's part of the config, or from what the kind's remote runner
// said when it last connected. It reports false when no runner runs the kind.
func (s *Server) capOf(kind string) (runner.Limits, bool) {
	k := s.kinds[kind]
	switch {
	case k == nil:
		return runner.Limits{}, false
	case k.runner != "":
		return s.runners.capOf(k.runner, kind), true
	case s.cfg.Runner == nil:
		return runner.Limits{}, false
	}
	return s.cfg.Runner.caps[kind], true
}

// KindLimits gives the limits of a kind's units, or false when no runner runs the kind, or there is no such kind.
func (s *Server) KindLimits(kind string) (KindLimits, bool) {
	limitCap, ok := s.capOf(kind)
	if !ok {
		return KindLimits{}, false
	}
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	return KindLimits{Cap: limitCap, Set: s.limits.set[kind]}, true
}

// SetKindLimits sets the limits of a kind's units. A field of 0 takes the cap. Only units that start later get them.
func (s *Server) SetKindLimits(kind string, l runner.Limits) (KindLimits, error) {
	limitCap, ok := s.capOf(kind)
	switch {
	case s.kinds[kind] == nil:
		return KindLimits{}, ErrNoKind
	case !ok:
		return KindLimits{}, ErrNoRunner
	}
	if err := limitCap.Allows(l); err != nil {
		return KindLimits{}, err
	}
	s.limits.mu.Lock()
	defer s.limits.mu.Unlock()
	set := maps.Clone(s.limits.set)
	set[kind] = l
	if l == (runner.Limits{}) {
		delete(set, kind)
	}
	if err := writeJSONFile(s.limits.path, limitsFile{Version: 1, Kinds: set}); err != nil {
		return KindLimits{}, err
	}
	s.limits.set = set
	return KindLimits{Cap: limitCap, Set: l}, nil
}

// spawnLimits gives the limits that a session's server or sidecar asks the runner for: the kind's, with the
// project's lower memory per session.
func (s *Server) spawnLimits(p Project) runner.Limits {
	k, ok := s.KindLimits(p.Kind)
	if !ok {
		return runner.Limits{}
	}
	l := k.allowed()
	l.MemoryMax = lowerLimit(l.MemoryMax, p.MemoryMax)
	return l
}

// lowerLimit gives the lower of two limits, where 0 is no limit.
func lowerLimit(a, b int64) int64 {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}
