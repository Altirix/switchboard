package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// This file is a session on the runner's host: its folders, its sidecars and the lines that they write.

// session is one session, or one probe, of the runner.
type session struct {
	id      string // the session id, or "probe-<kind>", or "probe-<kind>_<endpoint>"
	project string
	kind    string
	k       Kind
	// endpoint is the kind's endpoint with a server of its own that the session runs, or "". server is the server
	// that it runs.
	endpoint string
	server   Command
	dir      string // holds work and home
	sockets  string
	// shared is true for a session of a shared runner: its folder is the gateway's, and only the gateway removes it.
	// A probe is never shared.
	shared bool

	mu sync.Mutex
	// workdir is the working folder that the session's last start named, or "" for its folder's work.
	workdir  string
	sidecars *sidecar.Group
	// subs get each line that the sidecars write.
	subs map[chan SidecarLine]struct{}
	// ended is closed when the session ends: its log streams end then.
	ended chan struct{}
}

// socketPath is the path of a sidecar's socket in dir.
func socketPath(dir, name string) string { return filepath.Join(dir, name+".sock") }

func (s *session) work() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workdir != "" {
		return s.workdir
	}
	return s.ownWork()
}

// ownWork is the work folder inside the session's folder, which a start that names no working folder uses.
func (s *session) ownWork() string { return filepath.Join(s.dir, "work") }
func (s *session) home() string    { return filepath.Join(s.dir, "home") }

// kindOf gives the kind of the runner's config named name, with the config's own copy of the name.
func (a *Agent) kindOf(name string) (string, Kind, bool) {
	for n, k := range a.cfg.Kinds {
		if n == name {
			return n, k, true
		}
	}
	return "", Kind{}, false
}

// newSession gives the runner's session for a start, and makes its folders. A session that runs already is kept, so
// a server that restarts finds its sidecars again.
func (a *Agent) newSession(r StartRequest) (*session, error) {
	kind, k, ok := a.kindOf(r.Kind)
	if !ok {
		return nil, fmt.Errorf("kind %q is not in the runner's config", r.Kind)
	}
	endpoint, server, ok := k.endpointOf(r.Endpoint)
	if !ok {
		return nil, fmt.Errorf("kind %s has no endpoint %q in the runner's config", kind, r.Endpoint)
	}
	if !a.cfg.Shared && (r.Workdir != "" || len(r.Locked) > 0) {
		return nil, errors.New("only a shared runner takes a working folder and locked paths")
	}
	var id, project, dir string
	shared := a.cfg.Shared && !r.Probe
	switch {
	case r.Probe:
		id, project = probeID(kind, endpoint), kind
		dir = filepath.Join(a.cfg.StateDir, "probe", strings.TrimPrefix(id, "probe-"))
	default:
		if id, ok = sessionID(r.Session); !ok {
			return nil, fmt.Errorf("session id %q is not valid", r.Session)
		}
		if project, ok = projectName(r.Project); !ok {
			return nil, fmt.Errorf("project %q is not a name", r.Project)
		}
		dir = filepath.Join(a.cfg.StateDir, "sessions", id)
		if shared {
			dir = filepath.Join(a.cfg.StateDir, "projects", project, "sessions", id)
		}
	}
	if r.Workdir != "" && !strings.HasPrefix(r.Workdir, dir+"/") {
		return nil, fmt.Errorf("the working folder %s is not inside the session folder", r.Workdir)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.sessions[id]; ok {
		return a.again(s, kind, project, endpoint, r.Workdir)
	}
	s := &session{
		id: id, project: project, kind: kind, k: k, endpoint: endpoint, server: server, dir: dir, sockets: runner.SocketDir(a.cfg.StateDir, id),
		shared: shared, workdir: r.Workdir,
		subs: map[chan SidecarLine]struct{}{}, ended: make(chan struct{}),
	}
	if err := a.makeFolders(s); err != nil {
		return nil, err
	}
	a.sessions[id] = s
	return s, nil
}

// again gives a running session for its new start, with the working folder of that start. The units of the session
// can write in its folder, so they could plant a link where a later working folder will be. So a shared runner checks
// it as it checks a new session's. It needs a.mu.
func (a *Agent) again(s *session, kind, project, endpoint, workdir string) (*session, error) {
	if s.kind != kind || s.project != project || s.endpoint != endpoint {
		return nil, fmt.Errorf("session %s runs already, for another kind, project or endpoint", s.id)
	}
	// Only a shared runner takes a working folder: newSession refuses one on any other runner.
	if workdir != "" {
		if err := runner.RealDir(a.cfg.StateDir, workdir); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.workdir = workdir
	s.mu.Unlock()
	return s, nil
}

// makeFolders makes a session's folders, open to the units' group. The sticky bit of the shared /tmp keeps one unit's
// files from the others, as on the machine's /tmp.
func (a *Agent) makeFolders(s *session) error {
	// Only a shared runner takes a working folder (newSession), so the other runners make their own work folder.
	dirs := []string{s.dir, s.ownWork(), s.home()}
	if s.shared {
		// The gateway makes the session's folders, where the units write. systemd resolves them by their paths later,
		// so none may go through a link.
		if err := errors.Join(runner.RealDir(a.cfg.StateDir, s.dir), runner.RealDir(a.cfg.StateDir, s.work())); err != nil {
			return err
		}
		dirs = nil
	}
	for _, d := range dirs {
		if err := a.groupDir(d, 0o770); err != nil {
			return err
		}
	}
	// The sticky bit keeps a unit from renaming the runner's entries, such as the shared /tmp, which systemd binds
	// by its path later.
	if len(s.k.Sidecars) > 0 {
		// The gateway dials a sidecar's socket for the portal. So the group may pass through the parent of the
		// sessions' socket folders, but not list it.
		if err := a.groupDir(filepath.Dir(s.sockets), 0o710); err != nil {
			return err
		}
		if err := a.groupDir(s.sockets, 0o770|os.ModeSticky); err != nil {
			return err
		}
	}
	if s.k.SharedTmp {
		return a.groupDir(filepath.Join(s.sockets, "tmp"), 0o770|os.ModeSticky)
	}
	return nil
}

// groupDir makes a folder with mode, and gives it to the units' group. The mode is set again, as the umask may have
// cleared bits.
func (a *Agent) groupDir(d string, mode os.FileMode) error {
	err := errors.Join(os.MkdirAll(d, 0o700), os.Chmod(d, mode))
	if err == nil && a.ChownGroup != nil {
		err = a.ChownGroup(d)
	}
	if err != nil {
		return fmt.Errorf("folder: %w", err)
	}
	return nil
}

// values are the values of the templates, with the runner's own paths.
func (s *session) values() runner.Values {
	v := runner.Values{"{session}": s.id, "{project}": s.project, "{workspace}": s.work(), "{home}": s.home()}
	for name := range s.k.Sidecars {
		v["{sidecar."+name+".socket}"] = socketPath(s.sockets, name)
	}
	return v
}

// vars are the SWITCHBOARD_ variables of the session's units.
func (s *session) vars(client string, probe bool) map[string]string {
	vars := map[string]string{
		"SWITCHBOARD_SESSION": s.id, "SWITCHBOARD_PROJECT": s.project, "SWITCHBOARD_WORKDIR": s.work(),
		"SWITCHBOARD_HOME": s.home(),
	}
	if s.shared {
		vars["SWITCHBOARD_SAMPLES"] = s.projectDir("samples")
	}
	if s.endpoint != "" {
		vars["SWITCHBOARD_ENDPOINT"] = s.endpoint
	}
	if probe {
		vars["SWITCHBOARD_PROBE"] = "1"
	} else {
		vars["SWITCHBOARD_CLIENT"] = client
	}
	for name := range s.k.Sidecars {
		vars[runner.SidecarVar(name)] = socketPath(s.sockets, name)
	}
	return vars
}

// projectDir is a folder of the session's project in the gateway's state folder, such as its samples.
func (s *session) projectDir(name string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(s.dir)), name)
}

// unitSpec is a unit of the session, with its limits and folders. A shared session's units see the project's
// samples and cache read only, and its locked paths read only.
func (a *Agent) unitSpec(s *session, unit string, limits runner.Limits, grace time.Duration, argv, env, locked []string) runner.UnitSpec {
	u := runner.UnitSpec{
		Unit: unit, User: s.k.User, Group: a.cfg.Group, Limits: limits, StateDir: a.cfg.StateDir, SessionDir: s.dir,
		Workdir: s.work(), Grace: grace, Env: env, Command: argv,
	}
	if s.shared {
		u.ReadOnly = []string{s.projectDir("samples"), s.projectDir("cache")}
		u.Locked = runner.Lockable(a.log, u.Workdir, locked)
	}
	if len(s.k.Sidecars) > 0 {
		u.Writable = []string{s.sockets}
	}
	if s.k.SharedTmp {
		u.Tmp = filepath.Join(s.sockets, "tmp")
	}
	return u
}

// startSidecars starts the session's sidecars, unless they all run already.
func (a *Agent) startSidecars(ctx context.Context, s *session, r StartRequest, limits runner.Limits) error {
	if len(s.k.Sidecars) == 0 {
		return nil
	}
	s.mu.Lock()
	g := s.sidecars
	s.mu.Unlock()
	if g != nil && g.Alive() {
		return nil
	}
	if g != nil {
		g.Stop(r.Grace)
	}
	values, base := s.values(), s.vars(r.Client, r.Probe)
	specs := make([]sidecar.Spec, 0, len(s.k.Sidecars))
	for _, name := range slices.Sorted(maps.Keys(s.k.Sidecars)) {
		sc := s.k.Sidecars[name]
		argv, env := runner.Expand(sc.Command, sc.Env, values, base)
		specs = append(specs, sidecar.Spec{
			Name: name, Path: argv[0], Args: argv[1:], Env: env, Dir: s.work(), Socket: socketPath(s.sockets, name),
			WaitSocket: sc.Ready == "socket", Timeout: time.Duration(sc.StartTimeout),
		})
	}
	g, err := sidecar.Start(ctx, specs, r.Grace, a.sidecarStarter(s, limits, r.Grace, r.Locked))
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.sidecars = g
	s.mu.Unlock()
	return nil
}

// sidecarStarter starts each sidecar in a unit like the server's. What it writes goes to the session's log streams.
func (a *Agent) sidecarStarter(s *session, limits runner.Limits, grace time.Duration, locked []string) sidecar.Starter {
	return func(_ context.Context, sc sidecar.Spec) (sidecar.Process, error) {
		unit := runner.SidecarUnit(s.id, sc.Name)
		spec := a.unitSpec(s, unit, limits, grace, append([]string{sc.Path}, sc.Args...), sc.Env, locked)
		out := &lineWriter{emit: func(line string) { s.publish(SidecarLine{Sidecar: sc.Name, Line: line}) }}
		u, _, err := a.startUnit(spec, false, out, out)
		if err != nil {
			return nil, err
		}
		return u, nil
	}
}

// publish passes a sidecar's line to each log stream of the session. A stream that does not keep up loses lines.
func (s *session) publish(l SidecarLine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- l:
		default:
		}
	}
}

// subscribe gives a channel of the sidecars' lines. cancel ends it.
func (s *session) subscribe() (lines <-chan SidecarLine, cancel func()) {
	ch := make(chan SidecarLine, 256)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}

// stop stops the session's sidecars.
func (s *session) stop(grace time.Duration) {
	s.mu.Lock()
	g := s.sidecars
	s.sidecars = nil
	s.mu.Unlock()
	if g != nil {
		g.Stop(grace)
	}
}

// endSession stops a session's sidecars. With remove, it also deletes its folders and forgets it.
func (a *Agent) endSession(id string, remove bool, grace time.Duration) {
	a.mu.Lock()
	s := a.sessions[id]
	if remove {
		delete(a.sessions, id)
	}
	a.mu.Unlock()
	if s == nil {
		return
	}
	s.stop(grace)
	if !remove {
		return
	}
	close(s.ended)
	dirs := []string{s.sockets}
	if !s.shared {
		dirs = append(dirs, s.dir)
	}
	errs := []error{}
	root, err := os.OpenRoot(a.cfg.StateDir)
	if err == nil {
		defer func() { _ = root.Close() }()
		for _, d := range dirs {
			// Each folder is in the state folder: the root keeps a link from taking the removal out of it.
			rel, _ := filepath.Rel(a.cfg.StateDir, d)
			errs = append(errs, root.RemoveAll(rel))
		}
	}
	errs = append(errs, err)
	if err := errors.Join(errs...); err != nil {
		a.log.Warn("cannot remove the session's folders", "session", s.id, "error", err.Error())
	}
}

// dropAll ends every session: the gateway is gone.
func (a *Agent) dropAll() {
	a.mu.Lock()
	ids := slices.Collect(maps.Keys(a.sessions))
	a.mu.Unlock()
	for _, id := range ids {
		a.endSession(id, true, 0)
	}
}

// lineWriter gives each whole line written to it to emit.
type lineWriter struct {
	mu   sync.Mutex
	buf  []byte
	emit func(string)
}

// maxSidecarLine is the longest line of a sidecar that is passed on whole. A longer one is cut.
const maxSidecarLine = 4096

// maxLogLine is the longest line of a log stream: a SidecarLine in JSON, which may write each byte of the line as a
// six-byte escape.
const maxLogLine = 8 * maxSidecarLine

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 && len(w.buf) <= maxSidecarLine {
			return len(p), nil
		}
		next := i + 1
		if i < 0 || i > maxSidecarLine {
			i, next = maxSidecarLine, maxSidecarLine
		}
		line := strings.TrimRight(string(w.buf[:i]), "\r")
		w.buf = w.buf[next:]
		if line != "" {
			w.emit(line)
		}
	}
}
