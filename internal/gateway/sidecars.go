package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		vars["SWITCHBOARD_SIDECAR_"+strings.ToUpper(strings.ReplaceAll(name, "-", "_"))] = path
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

// sidecarStarter starts each sidecar through the runner, in a unit like the server's of req, or gives nil without the
// runner: the sidecars are then child processes.
func (s *Server) sidecarStarter(req runner.Request, grace time.Duration) sidecar.Starter {
	if s.cfg.Runner == nil {
		return nil
	}
	return func(ctx context.Context, sc sidecar.Spec) (sidecar.Process, error) {
		r := req
		r.Sidecar, r.Command, r.Env, r.Dir, r.Grace = sc.Name, append([]string{sc.Path}, sc.Args...), sc.Env, sc.Dir, grace
		return runner.StartSidecar(ctx, s.cfg.Runner.Socket, r, sc.Stderr)
	}
}

// makeSocketDir makes a socket folder. With the runner, the units make their sockets in it through the group. The
// sticky bit keeps them from renaming the gateway's tmp folder, which systemd binds by its path. For a kind with
// sharedTmp, it also makes the folder that the runner binds at /tmp in each unit of the session.
func (s *Server) makeSocketDir(dir string, k *kindState) error {
	mode := os.FileMode(0o700)
	if s.cfg.Runner != nil {
		mode = 0o770 | os.ModeSticky
	}
	// The mode is set again, as the umask may have cleared the group's bits.
	if err := errors.Join(os.MkdirAll(dir, mode), os.Chmod(dir, mode)); err != nil {
		return fmt.Errorf("socket directory: %w", err)
	}
	if !k.SharedTmp {
		return nil
	}
	// The sticky bit keeps one unit's files from the others, as on the machine's /tmp.
	tmp := filepath.Join(dir, "tmp")
	if err := errors.Join(os.MkdirAll(tmp, 0o700), os.Chmod(tmp, mode|os.ModeSticky)); err != nil {
		return fmt.Errorf("tmp directory: %w", err)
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
	if err := s.srv.makeSocketDir(dir, k); err != nil {
		return err
	}
	req := runner.Request{Kind: s.project.Kind, Project: s.project.Name, Session: s.id, Locked: s.locked(ctx), Limits: s.srv.spawnLimits(s.project.Project)}
	specs := k.sidecarSpecs(expand, dir, s.Workdir(), s.envVars(), &logWriter{log: s.srv.opt.Log, session: s.id})
	g, err := sidecar.Start(ctx, specs, s.grace(), s.srv.sidecarStarter(req, s.grace()))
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
	if s.project.kind.runner != "" {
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
