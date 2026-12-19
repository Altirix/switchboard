package gateway

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// sockets gives the socket path of each sidecar of the kind, in dir.
func (k *kindState) sockets(dir string) map[string]string {
	out := make(map[string]string, len(k.Sidecars))
	for name := range k.Sidecars {
		out[name] = socketPath(dir, name)
	}
	return out
}

// sidecarVars gives SWITCHBOARD_SIDECAR_<NAME> for the socket of each sidecar, such as SWITCHBOARD_SIDECAR_MY_ENGINE
// for the sidecar my-engine.
func sidecarVars(sockets map[string]string) map[string]string {
	vars := make(map[string]string, len(sockets))
	for name, path := range sockets {
		vars[runner.SidecarVar(name)] = path
	}
	return vars
}

// sidecarSpecs gives the kind's sidecars, in the order of their names, with the templates replaced. base is the
// environment that each sidecar gets before its own env.
func (k *kindState) sidecarSpecs(expand func(string) string, sockDir, dir string, base map[string]string, stderr io.Writer) []sidecar.Spec {
	specs := make([]sidecar.Spec, 0, len(k.Sidecars))
	for _, name := range slices.Sorted(maps.Keys(k.Sidecars)) {
		sc := k.Sidecars[name]
		vars := maps.Clone(base)
		for key, v := range sc.Env {
			vars[key] = expand(v)
		}
		specs = append(specs, sidecar.Spec{
			Name: name, Path: sc.Command[0], Args: expandAll(expand, sc.Command[1:]), Env: environ(vars), Dir: dir,
			Socket: socketPath(sockDir, name), WaitSocket: sc.Ready == "socket", Timeout: time.Duration(sc.StartTimeout),
			Stderr: stderr,
		})
	}
	return specs
}

// makeSocketDir makes the socket folder of the gateway's own sidecars, which only the gateway uses.
func makeSocketDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("socket directory: %w", err)
	}
	return nil
}

// startSidecars starts the session's sidecars before its server. Sidecars that all still run are kept: a server
// that crashed finds its sidecars again.
func (s *Session) startSidecars(ctx context.Context, expand func(string) string) error {
	k := s.project.kind
	if len(k.Sidecars) == 0 {
		return nil
	}
	g := locked(&s.mu, func() *sidecar.Group { return s.sidecars })
	if g != nil && g.Alive() {
		return nil
	}
	s.stopSidecars()
	dir := SocketDir(s.srv.cfg.StateDir, s.id)
	if err := makeSocketDir(dir); err != nil {
		return err
	}
	specs := k.sidecarSpecs(expand, dir, s.Workdir(), s.envVars(), &logWriter{log: s.srv.opt.Log, session: s.id})
	g, err := sidecar.Start(ctx, specs, s.grace(), nil)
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
		if err := os.RemoveAll(SocketDir(s.srv.cfg.StateDir, s.id)); err != nil {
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
