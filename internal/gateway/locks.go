package gateway

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/remote"
)

// locked gives the absolute paths that the Lockers of the session's kind lock at the server's start. Without the
// runner, nothing enforces a lock, so it asks no Locker.
func (s *Session) locked(ctx context.Context) []string {
	if !s.LocksEnforced() {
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

// WhileBound runs fn when the session has a server that runs. No server of the session starts or stops meanwhile: it
// first waits for a start that runs, so fn sees the locks of that start. Without a server it does nothing. fn must not
// call the server. A lock that a Locker takes in Locked comes after this one, so never call WhileBound with it held.
func (s *Session) WhileBound(fn func() error) error {
	s.bindLock.Lock()
	defer s.bindLock.Unlock()
	if s.State() != StateBound {
		return nil
	}
	return fn()
}

// SetWritable makes paths of the work directory writable again for the server and the sidecars, or read only, while
// they run. The paths are relative to the work directory. Without the runner it does nothing. Call it in WhileBound:
// the Lockers give the paths at the start of a server.
func (s *Session) SetWritable(ctx context.Context, paths []string, writable bool) error {
	if !s.LocksEnforced() {
		return nil
	}
	c, err := s.srv.runners.client(LocalRunner)
	if err != nil {
		return err
	}
	var errs []error
	for _, rel := range paths {
		if p, ok := s.inWorkdir(rel); ok {
			errs = append(errs, c.Bind(ctx, remote.BindRequest{Session: s.id, Path: p, ReadOnly: !writable}))
		}
	}
	return errors.Join(errs...)
}

// Paused runs fn while the server and the sidecars of the session stand still, so that they cannot swap a file for a
// link while fn reads the work directory. fn must use the context that it gets, and must not call the server. Without
// the runner it only runs fn: the server then has the gateway's user, and can read the same files itself. It does so
// too when the session ends and the runner is away: the runner stops the server itself. But it never does so for an
// orphan, whose server the runner may keep.
func (s *Session) Paused(ctx context.Context, fn func(context.Context) error) error {
	if !s.LocksEnforced() {
		return fn(ctx)
	}
	c, err := s.srv.runners.client(LocalRunner)
	switch {
	case err == nil:
		return c.Paused(ctx, s.id, fn)
	case s.State() == StateBound || s.orphan.Load():
		return err
	}
	return fn(ctx)
}

// LocksEnforced reports whether the runner enforces the Lockers' paths for this session's server: the runner of the
// gateway's host runs it.
func (s *Session) LocksEnforced() bool { return s.project.kind.runs == LocalRunner }
