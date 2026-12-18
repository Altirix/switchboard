package gateway

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/runner"
)

// locked gives the absolute paths that the Lockers of the session's kind lock at the server's start. Without the
// runner, nothing enforces a lock, so it asks no Locker.
func (s *Session) locked(ctx context.Context) []string {
	if s.srv.cfg.Runner == nil {
		return nil
	}
	var out []string
	for _, l := range hooks[Locker](s.project.kind.caps) {
		for _, rel := range l.Locked(ctx, s) {
			if p, ok := s.inWorkdir(rel); ok {
				out = append(out, p)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// inWorkdir gives the absolute path of a path relative to the work directory, when it stays inside it.
func (s *Session) inWorkdir(rel string) (string, bool) {
	work := s.Workdir()
	p := filepath.Join(work, filepath.FromSlash(strings.TrimSuffix(rel, "/")))
	return p, strings.HasPrefix(p, work+string(filepath.Separator))
}

// SetWritable makes paths of the work directory writable again for the server and the sidecars, or read only, while
// they run. The paths are relative to the work directory. Without the runner, or before the server starts, it does
// nothing: the Lockers give the paths at the start.
func (s *Session) SetWritable(ctx context.Context, paths []string, writable bool) error {
	if s.srv.cfg.Runner == nil || s.State() != StateBound {
		return nil
	}
	units := []string{runner.SessionUnit(s.id)}
	for _, name := range slices.Sorted(maps.Keys(s.project.kind.Sidecars)) {
		units = append(units, runner.SidecarUnit(s.id, name))
	}
	var errs []error
	for _, rel := range paths {
		p, ok := s.inWorkdir(rel)
		if !ok {
			continue
		}
		for _, unit := range units {
			errs = append(errs, runner.Bind(ctx, s.srv.cfg.Runner.Socket, unit, p, !writable))
		}
	}
	return errors.Join(errs...)
}

// LocksEnforced reports whether the runner enforces the Lockers' paths for this session's server.
func (s *Session) LocksEnforced() bool { return s.srv.cfg.Runner != nil }
