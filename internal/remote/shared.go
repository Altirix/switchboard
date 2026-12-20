package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file has the calls of a shared runner only: the locks of a live session, and the builds.

// checkGatewayUser refuses a gateway whose user is the user of a kind. The units of that kind could then read the
// gateway's state and its token, and dial the runner's socket as the gateway.
func (a *Agent) checkGatewayUser(c net.Conn) error {
	uid, err := peerUID(c)
	if err != nil {
		return fmt.Errorf("the gateway's user: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(a.cfg.Kinds)) {
		u, err := user.Lookup(a.cfg.Kinds[name].User)
		if err == nil && u.Uid == strconv.FormatUint(uint64(uid), 10) {
			return fmt.Errorf("kind %s runs as the gateway's user %s: give it a user of its own", name, u.Username)
		}
	}
	return nil
}

// peerUID gives the user of the process at the other end of a unix connection.
func peerUID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

// bind makes a path read only, or writable again, in each unit of a live session. A session with no live unit has
// nothing to bind: its next start takes its locked paths.
func (a *Agent) bind(w http.ResponseWriter, r *http.Request) {
	var req BindRequest
	if err := decodeBody(r, &req); err != nil || !sessionRE.MatchString(req.Session) {
		a.refuse(w, http.StatusBadRequest, errors.Join(err, errors.New("a session id is required")))
		return
	}
	a.mu.Lock()
	s := a.sessions[req.Session]
	a.mu.Unlock()
	if s == nil || !s.shared {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := runner.Bind(a.log, a.cfg.Systemctl, a.unitsOf(s), s.dir, req.Path, req.ReadOnly); err != nil {
		a.refuse(w, http.StatusConflict, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// unitsOf gives the units of a session that run now: its server's and its sidecars'.
func (a *Agent) unitsOf(s *session) []string {
	names := make([]string, 0, 1+len(s.k.Sidecars))
	names = append(names, runner.SessionUnit(s.id))
	for _, sc := range slices.Sorted(maps.Keys(s.k.Sidecars)) {
		names = append(names, runner.SidecarUnit(s.id, sc))
	}
	var out []string
	for _, n := range names {
		if unit, ok := a.own(n); ok {
			out = append(out, unit)
		}
	}
	return out
}

// build runs a builder of the runner's config in a build's folder, and answers when it ends. The unit has no network,
// and sees the project's samples read only. When the gateway cancels the request, the runner kills the unit.
func (a *Agent) build(w http.ResponseWriter, r *http.Request) {
	var req BuildRequest
	err := decodeBody(r, &req)
	kind, k, ok := a.kindOf(req.Kind)
	name, okName := projectName(req.Project)
	id, okID := sessionID(req.ID)
	switch {
	case err != nil:
	case !ok:
		err = fmt.Errorf("kind %q is not in the runner's config", req.Kind)
	case !okName || !okID:
		err = errors.New("a project and a build id are required")
	}
	if err != nil {
		a.refuse(w, http.StatusBadRequest, err)
		return
	}
	project := filepath.Join(a.cfg.StateDir, "projects", name)
	samples, work := filepath.Join(project, "samples"), runner.BuildDir(project, id)
	c, values, err := runner.BuilderCommand(req.Builder, k.Cache, k.View, samples, work, req.Vars)
	if err == nil {
		err = runner.RealDir(a.cfg.StateDir, work)
	}
	if err != nil {
		a.refuse(w, http.StatusBadRequest, fmt.Errorf("kind %s: %w", kind, err))
		return
	}
	argv, env := runner.Expand(c.Command, c.Env, values, nil)
	unit := runner.BuildUnit(id)
	// The build's output goes to the journal, through systemd-run's.
	out := &lineWriter{emit: func(line string) { a.log.Info("unit stderr", "unit", logtext.Clean(unit), "line", logtext.Clean(line)) }}
	u, _, err := a.startUnit(runner.UnitSpec{
		Unit: unit, User: k.User, Group: a.cfg.Group, Limits: mustCap(k), StateDir: a.cfg.StateDir, SessionDir: work,
		Workdir: work, ReadOnly: []string{samples}, Env: env, Command: argv, Build: true,
	}, false, out, out)
	if err != nil {
		a.refuse(w, http.StatusConflict, err)
		return
	}
	stop := context.AfterFunc(r.Context(), func() { u.Signal(true) })
	<-u.done
	stop()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(BuildResult{Exit: exitCode(u.err)})
}

// exitCode gives the exit code of a unit that systemd-run waited for, or -1 when it did not exit by itself.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	return -1
}
