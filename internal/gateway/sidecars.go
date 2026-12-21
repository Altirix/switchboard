package gateway

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// startSidecars starts the sidecars of a session or a probe on the gateway's host. It makes their socket folder, which
// only the gateway uses.
func startSidecars(ctx context.Context, pl *runner.Session, grace time.Duration, stderr io.Writer) (*sidecar.Group, error) {
	if err := os.MkdirAll(pl.Sockets, 0o700); err != nil {
		return nil, fmt.Errorf("socket directory: %w", err)
	}
	return sidecar.Start(ctx, pl.SidecarSpecs(stderr), grace, nil)
}

// startSidecars starts the session's sidecars before its server. Sidecars that all still run are kept: a server
// that crashed finds its sidecars again.
func (s *Session) startSidecars(ctx context.Context, pl *runner.Session) error {
	if len(pl.Sidecars) == 0 {
		return nil
	}
	g := locked(&s.mu, func() *sidecar.Group { return s.sidecars })
	if g != nil && g.Alive() {
		return nil
	}
	s.stopSidecars()
	g, err := startSidecars(ctx, pl, s.grace(), &logWriter{log: s.srv.opt.Log, session: s.id})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.sidecars = g
	s.mu.Unlock()
	return nil
}

// stopSidecars stops the session's sidecars and removes their sockets.
func (s *Session) stopSidecars() {
	if s.project.kind.runs != "" {
		// At the end, the runner also deletes the session's folders. A restart keeps them.
		s.endRemote(s.leaving())
		return
	}
	s.mu.Lock()
	g := s.sidecars
	s.sidecars = nil
	s.mu.Unlock()
	if g != nil {
		g.Stop(s.grace())
	}
	if len(s.project.kind.Sidecars) > 0 {
		if err := os.RemoveAll(runner.SocketDir(s.srv.cfg.StateDir, s.id)); err != nil {
			s.Log().Warn("cannot remove the socket directory", "error", err.Error())
		}
	}
}

// sidecarStatus is the state of each sidecar for workspace_status, or nil when the kind has none.
func (s *Session) sidecarStatus() []sidecar.Status {
	if len(s.project.kind.Sidecars) == 0 {
		return nil
	}
	g := locked(&s.mu, func() *sidecar.Group { return s.sidecars })
	if g == nil {
		return []sidecar.Status{}
	}
	return g.Status()
}
