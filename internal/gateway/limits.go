package gateway

import (
	"context"
	"errors"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/state"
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
// kindLimits holds the owner's limits of each kind, by kind name.
var kindLimits state.Coll[runner.Limits] = "kind-limits"

// loadLimits moves an old limits.json into the store.
func loadLimits(ctx context.Context, st *state.Store, stateDir string) error {
	return st.Import(ctx, stateDir, "limits.json", func(tx *state.Tx, b []byte) error {
		var f struct {
			Kinds map[string]runner.Limits `json:"kinds"`
		}
		if err := decodeV1(b, "limits", &f); err != nil {
			return err
		}
		for kind, l := range f.Kinds {
			if err := kindLimits.Put(tx, kind, l); err != nil {
				return err
			}
		}
		return nil
	})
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
	set, _, err := kindLimits.Read(s.base, s.opt.State, kind)
	if err != nil {
		s.opt.Log.Error("cannot read the limits", "kind", kind, "error", err.Error())
	}
	return KindLimits{Cap: limitCap, Set: set}, true
}

// SetKindLimits sets the limits of a kind's units. A field of 0 takes the cap. Only units that start later get them.
func (s *Server) SetKindLimits(ctx context.Context, kind string, l runner.Limits) (KindLimits, error) {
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
	err := s.opt.State.Update(ctx, func(tx *state.Tx) error {
		if l == (runner.Limits{}) {
			return kindLimits.Delete(tx, kind)
		}
		return kindLimits.Put(tx, kind, l)
	})
	if err != nil {
		return KindLimits{}, err
	}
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
