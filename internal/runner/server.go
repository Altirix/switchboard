package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
)

// Config is the runner's config file. The NixOS module writes it.
type Config struct {
	// Socket is the path of the runner's unix socket.
	Socket string `json:"socket"`
	// SocketGroup may open the socket: the gateway's group.
	SocketGroup string `json:"socketGroup"`
	// SocketUser is the only user whose connections the runner answers: the gateway's user. The servers share the
	// socket's group, so the group alone does not keep them out.
	SocketUser string `json:"socketUser"`
	// StateDir is the gateway's state folder.
	StateDir string `json:"stateDir"`
	// Group is the group of each unit, so the gateway and the server share the session's files.
	Group string `json:"group"`
	// SystemdRun and Systemctl are the paths of the systemd tools. The defaults find them on PATH.
	SystemdRun string `json:"systemdRun,omitempty"`
	Systemctl  string `json:"systemctl,omitempty"`
	// Kinds are the kinds that the runner starts, by name.
	Kinds map[string]Kind `json:"kinds"`
}

// Kind is what the runner sets for each unit of a kind, and the commands that the units may run.
type Kind struct {
	// User runs the server. It must not be root.
	User string `json:"user"`
	// MemoryMax and TasksMax are the unit's limits, as systemd reads them, such as "2G" and "512". They are also the
	// cap of the limits that a spawn of a session may ask for.
	MemoryMax string `json:"memoryMax,omitempty"`
	TasksMax  string `json:"tasksMax,omitempty"`
	// Server, Endpoints, Sidecars, Cache and View are the kind's commands, as in the gateway's config: a spawn runs
	// one of them, or is refused. Endpoints holds only the endpoints with a server of their own, and View only a
	// render view's builder.
	Server    Command             `json:"server"`
	Endpoints map[string]Endpoint `json:"endpoints,omitempty"`
	Sidecars  map[string]Command  `json:"sidecars,omitempty"`
	Cache     *Command            `json:"cache,omitempty"`
	View      *Command            `json:"view,omitempty"`
}

// LoadConfig reads and checks a config file.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the command line of the service.
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return c, c.complete()
}

// complete checks and completes the config. Its error joins the problem of each kind, and of the rest, that has one.
// It checks the config only: the socket, the group and the users are the host's, and the runner meets them later.
func (c *Config) complete() error {
	var problems []error
	if !filepath.IsAbs(c.Socket) || !filepath.IsAbs(c.StateDir) || c.Group == "" {
		problems = append(problems, errors.New("config: an absolute socket and stateDir, and a group, are required"))
	}
	if c.SocketUser == "" {
		problems = append(problems, errors.New("config: a socketUser is required: the gateway's user"))
	}
	if c.SystemdRun == "" {
		c.SystemdRun = "systemd-run"
	}
	if c.Systemctl == "" {
		c.Systemctl = "systemctl"
	}
	if len(c.Kinds) == 0 {
		problems = append(problems, errors.New("config: no kinds"))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Kinds)) {
		k := c.Kinds[name]
		if !nameRE.MatchString(name) || k.User == "" || k.User == "root" || k.User == c.SocketUser {
			problems = append(problems, fmt.Errorf("config: kind %q needs a name and a user that is neither root nor the socketUser", name))
			continue
		}
		if _, err := k.cap(); err != nil {
			problems = append(problems, fmt.Errorf("config: kind %s: %w", name, err))
		}
		if err := k.checkCommands(); err != nil {
			problems = append(problems, fmt.Errorf("config: kind %s: %w", name, err))
		}
	}
	return errors.Join(problems...)
}

// Server is the runner.
type Server struct {
	cfg Config
	log *slog.Logger

	mu sync.Mutex
	// units are the units that run now, with the folder that each may bind in, so a signal or a bind goes only to a
	// unit that this runner started.
	units map[string]string
	// binding holds one bind at a time, from the freeze of the slice to its thaw.
	binding sync.Mutex
}

// NewServer makes a runner.
func NewServer(cfg Config, log *slog.Logger) *Server {
	return &Server{cfg: cfg, log: log, units: map[string]string{}}
}

// Serve answers connections on l until it is closed.
func (s *Server) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("runner: accept: %w", err)
		}
		go s.handle(c)
	}
}

// requestTimeout bounds the read of a request.
const requestTimeout = 10 * time.Second

func (s *Server) handle(c net.Conn) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		_ = c.Close()
		return
	}
	_ = uc.SetReadDeadline(time.Now().Add(requestTimeout))
	line, err := readLine(uc)
	_ = uc.SetReadDeadline(time.Time{})
	var req Request
	if err == nil {
		err = json.Unmarshal(line, &req)
	}
	if err == nil {
		err = req.check()
	}
	if err == nil && req.Op != OpSpawn {
		switch req.Op {
		case OpSignal:
			err = s.signal(req.Unit, req.Signal)
		case OpBind:
			err = s.bind(req.Unit, req.Path, req.ReadOnly)
		}
		s.answer(uc, Response{Unit: req.Unit}, err)
		_ = uc.Close()
		return
	}
	var args []string
	if err == nil {
		args, err = s.spawnArgs(&req)
	}
	if err != nil {
		s.answer(uc, Response{}, err)
		_ = uc.Close()
		return
	}
	// Only a session's server and sidecars take a bind, in their session folder.
	dir := ""
	if !req.Probe && req.Builder == "" {
		dir = filepath.Join(s.cfg.StateDir, "projects", req.Project, "sessions", req.Session)
	}
	s.run(uc, req.unitName(), dir, args, req.Sidecar != "")
}

func (s *Server) answer(c net.Conn, resp Response, err error) {
	if err != nil {
		resp = Response{Error: err.Error()}
		s.log.Warn("request refused", "error", err.Error())
	}
	_ = writeResponse(bufio.NewWriter(c), resp)
}

// run starts systemd-run with the connection as its standard input and output, and waits for it. A sidecar reads
// nothing: its input is empty, and the runner watches the connection in its place.
func (s *Server) run(c *net.UnixConn, unit, dir string, args []string, sidecar bool) {
	defer func() { _ = c.Close() }()
	if !s.claim(unit, dir) {
		s.answer(c, Response{}, fmt.Errorf("unit %s runs already", unit))
		return
	}
	defer s.unclaim(unit)
	f, err := c.File()
	if err != nil {
		s.answer(c, Response{}, fmt.Errorf("socket: %w", err))
		return
	}
	defer func() { _ = f.Close() }()
	s.answer(c, Response{Unit: unit}, nil)
	// The arguments come from the checked request and the runner's config. The unit outlives the request, so no
	// context ends it. systemd-run gets the runner's environment.
	cmd := guard.Detached(os.Environ(), s.cfg.SystemdRun, args...)
	cmd.Stderr = &logWriter{log: s.log, unit: unit}
	build := slices.Contains(args, "--wait")
	switch {
	case sidecar:
		cmd.Stdout = f
		go s.stopWhenClosed(c, unit)
	case !build:
		cmd.Stdin, cmd.Stdout = f, f
	}
	s.log.Info("unit start", "unit", unit)
	err = cmd.Run()
	s.log.Info("unit end", "unit", unit, "result", fmt.Sprint(err))
	if sidecar {
		// c.File made the connection blocking, so Close would wait for the watcher's read. A shutdown wakes it, and
		// the unit is released first, so the watcher does not stop it.
		s.unclaim(unit)
		_ = c.CloseRead()
	}
	if build {
		// The build's output is in the journal. The runner, not the build, says how it ended.
		code := 0
		if err != nil {
			code = -1
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				code = ee.ExitCode()
			}
		}
		_ = writeResponse(bufio.NewWriter(c), Response{Unit: unit, Exit: &code})
	}
}

// stopWhenClosed stops a sidecar's unit when the gateway closes the connection, or dies. A server sees its input
// end then, but a sidecar reads nothing, so without this it would outlive the gateway.
func (s *Server) stopWhenClosed(c *net.UnixConn, unit string) {
	_, _ = io.Copy(io.Discard, c) // The gateway sends nothing: this returns when the connection closes.
	if _, ok := s.unitDir(unit); !ok {
		return // The unit has ended, and run closed the connection.
	}
	s.log.Info("the gateway closed the connection; stopping the unit", "unit", unit)
	if err := Systemctl(s.cfg.Systemctl, "stop", "--no-block", "--", unit); err != nil {
		s.log.Warn("cannot stop the unit", "unit", unit, "error", err.Error())
	}
}

func (s *Server) claim(unit, dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.units[unit]; ok {
		return false
	}
	s.units[unit] = dir
	return true
}

func (s *Server) unclaim(unit string) {
	s.mu.Lock()
	delete(s.units, unit)
	s.mu.Unlock()
}

func (s *Server) signal(unit, signal string) error {
	if _, ok := s.unitDir(unit); !ok {
		return fmt.Errorf("unit %s was not started by this runner, or has ended", unit)
	}
	return Systemctl(s.cfg.Systemctl, "kill", "--signal=SIG"+signal, "--", unit)
}

// bind makes path read only in a live unit, or writable again, with systemctl bind. The path must be in the unit's
// working folder and must not be a link: systemd follows a link, so a server could plant one to see another folder.
// A path that is not there has nothing to protect.
//
// systemd reads the path again after the runner's check. A unit of the session could swap in a link between the two
// and get another folder bound in. So the runner freezes every unit of its slice first, and checks only when systemd
// says that they are frozen: no unit runs from the check until the bind is in place. A unit that starts in the
// meantime starts frozen, as its cgroup is in the slice.
func (s *Server) bind(unit, path string, readOnly bool) error {
	dir, ok := s.unitDir(unit)
	if !ok || dir == "" {
		return fmt.Errorf("unit %s was not started by this runner, or has ended", unit)
	}
	if !strings.HasPrefix(path, dir+"/") {
		return fmt.Errorf("path %s is not inside the unit's folder", path)
	}
	s.binding.Lock()
	defer s.binding.Unlock()
	defer func() {
		if err := Systemctl(s.cfg.Systemctl, "thaw", "--", Slice); err != nil {
			s.log.Error("cannot thaw the units", "error", err.Error())
		}
	}()
	if err := s.freeze(); err != nil {
		return err
	}
	switch resolved, err := filepath.EvalSymlinks(path); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case resolved != path:
		return fmt.Errorf("path %s is a link, or is under one", path)
	}
	args := []string{"bind"}
	if readOnly {
		args = append(args, "--read-only")
	}
	return Systemctl(s.cfg.Systemctl, append(args, "--", unit, path, path)...)
}

// freeze freezes the units of the slice, and checks that systemd has frozen them all. systemd does nothing, and
// answers that it has worked, when a unit cannot be frozen.
func (s *Server) freeze() error {
	if err := Systemctl(s.cfg.Systemctl, "freeze", "--", Slice); err != nil {
		return err
	}
	// The runner's own arguments. It returns at once.
	out, err := guard.Detached(os.Environ(), s.cfg.Systemctl, "show", "--property=FreezerState", "--value", "--", Slice).Output()
	if err != nil {
		return fmt.Errorf("the freezer state of %s: %w", Slice, err)
	}
	if state := strings.TrimSpace(string(out)); state != "frozen" {
		return fmt.Errorf("the units of %s are %q, not frozen: the runner binds nothing while they run", Slice, state)
	}
	return nil
}

// Systemctl runs the systemctl at path, and gives its output in its error. The caller checks the unit: one that the
// runner started, after "--".
func Systemctl(path string, args ...string) error {
	// The verb is the caller's own, and the unit one that the runner started. It returns at once.
	out, err := guard.Detached(os.Environ(), path, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// unitDir gives the folder that a live unit may bind in, and whether this runner started the unit.
func (s *Server) unitDir(unit string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.units[unit]
	return d, ok
}

// spawnArgs checks a spawn request against the config and the file system, and gives the arguments of
// systemd-run.
func (s *Server) spawnArgs(r *Request) ([]string, error) {
	k, ok := s.cfg.Kinds[r.Kind]
	if !ok {
		return nil, fmt.Errorf("kind %s is not in the runner's config", r.Kind)
	}
	project := filepath.Join(s.cfg.StateDir, "projects", r.Project)
	f := folders{dir: filepath.Join(project, "sessions", r.Session), sockets: SocketDir(s.cfg.StateDir, r.Session)}
	var ro, rw []string
	switch {
	case r.Probe:
		f.dir, f.sockets = filepath.Join(s.cfg.StateDir, "probe", r.Kind), SocketDir(s.cfg.StateDir, "probe")
		if r.Endpoint != "" {
			f.dir = filepath.Join(f.dir, "endpoints", r.Endpoint)
		}
	case r.Builder != "":
		f.sockets = ""
		f.dir = BuildDir(project, r.Session)
		ro = append(ro, filepath.Join(project, "samples"))
	default:
		ro = append(ro, filepath.Join(project, "samples"), filepath.Join(project, "cache"))
	}
	f.work = filepath.Join(f.dir, "work")
	switch {
	case r.Builder != "":
		f.work = f.dir
	case r.Workdir != "":
		f.work = r.Workdir
	}
	if f.work != f.dir && !strings.HasPrefix(f.work, f.dir+"/") {
		return nil, fmt.Errorf("the working folder %s is not inside the session folder", f.work)
	}
	c, values, base, err := s.command(r, &k, f)
	if err != nil {
		return nil, err
	}
	argv, env := Expand(c.Command, c.Env, values, base)
	limits, err := s.limits(r)
	if err != nil {
		return nil, err
	}
	// systemd resolves the session folder, the socket folder and the samples by their paths in the state folder,
	// where no unit can write. The unit resolves the working folder and the locked paths in its own view.
	dir, work, sockets := f.dir, f.work, f.sockets
	if err := errors.Join(realDir(dir), realDir(work)); err != nil {
		return nil, err
	}
	// The gateway makes the socket folder only for a kind with sidecars.
	var tmp string
	if sockets != "" && realDir(sockets) == nil {
		rw = append(rw, sockets)
		if tmp, err = sharedTmp(sockets); err != nil {
			return nil, err
		}
	}
	return UnitArgs(UnitSpec{
		Unit: r.unitName(), User: k.User, Group: s.cfg.Group, Limits: limits,
		StateDir: s.cfg.StateDir, SessionDir: dir, ReadOnly: ro, Locked: s.lockable(work, r.Locked), Writable: rw, Tmp: tmp,
		Workdir: work, Grace: r.Grace, Env: env, Command: argv, Build: r.Builder != "",
	}), nil
}

// sharedTmp gives the session's shared /tmp in its socket folder, or "" when the session has none. systemd binds it
// by its path, later. The units of the session write in the socket folder, so one of them could swap tmp for a link
// in the meantime, and get another folder at /tmp. The gateway gives the folder the sticky bit: a unit can then not
// rename or remove an entry of the gateway, the folder's owner. So the runner takes tmp only when it is a folder of
// that owner, in a folder with the sticky bit or that only its owner may write.
func sharedTmp(sockets string) (string, error) {
	var st, tst syscall.Stat_t
	if err := syscall.Lstat(sockets, &st); err != nil {
		return "", fmt.Errorf("socket folder: %w", err)
	}
	tmp := filepath.Join(sockets, "tmp")
	switch err := syscall.Lstat(tmp, &tst); {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil || tst.Mode&syscall.S_IFMT != syscall.S_IFDIR || tst.Uid != st.Uid:
		return "", fmt.Errorf("the shared /tmp %s is not a folder of the socket folder's owner", tmp)
	case st.Mode&syscall.S_ISVTX == 0 && st.Mode&0o022 != 0:
		return "", fmt.Errorf("the socket folder %s has no sticky bit: a unit could swap its tmp for a link", sockets)
	}
	return tmp, nil
}

// limits gives a unit's limits: the kind's cap, or the lower limits that a session's spawn asks for. A probe and a
// build always get the cap.
func (s *Server) limits(r *Request) (Limits, error) {
	c, err := s.cfg.Kinds[r.Kind].cap()
	if err != nil || r.Probe || r.Builder != "" {
		return c, err
	}
	if err := c.Allows(r.Limits); err != nil {
		return Limits{}, err
	}
	return c.Apply(r.Limits), nil
}

// lockable gives the locked paths of a spawn that are in the working folder. The unit gets them as ReadOnlyPaths:
// systemd resolves each one in the unit's own view, after it has bound the session folder in, and only takes write
// access away there. So a link that a unit of the session plants in a locked path cannot bring another folder into
// view, whenever it swaps it in. systemd reads ReadOnlyPaths as a list: it splits it at white space, and reads quotes
// and backslashes. A path with one of these, or with ":", is left out.
func (s *Server) lockable(work string, paths []string) []string {
	var out []string
	for _, p := range paths {
		switch {
		case !strings.HasPrefix(p, work+"/"):
			s.log.Warn("a locked path is outside the working folder", "path", p)
		case strings.ContainsAny(p, " \t:\"'\\"):
			s.log.Warn("a locked path has a character that systemd reads in a list of paths", "path", p)
		default:
			out = append(out, p)
		}
	}
	return out
}

// BuildDir is the folder of a cache build in a project's folder. Only the build unit may write it.
func BuildDir(projectDir, id string) string { return filepath.Join(projectDir, "cache", ".build", id) }

// realDir refuses a path that is not a folder, or that a symlink leads to.
func realDir(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("folder: %w", err)
	}
	if resolved != path {
		return fmt.Errorf("folder %s goes through a symlink", path)
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", path)
	}
	return nil
}

// UnitSpec is what a unit gets.
type UnitSpec struct {
	Unit, User, Group             string
	Limits                        Limits
	StateDir, SessionDir, Workdir string
	// ReadOnly are folders of the state folder bound in read only, such as the samples.
	ReadOnly []string
	// Locked are paths in the unit's view that it gets read only, such as the units that the session does not hold.
	Locked []string
	// Writable are more folders bound in writable, such as the session's socket folder.
	Writable []string
	// Tmp, when set, is bound at /tmp and /var/tmp in place of a private /tmp, so the units of a session share it.
	Tmp          string
	Grace        time.Duration
	Env, Command []string
	// Build runs the unit with --wait in place of --pipe, and gives it no network but loopback.
	Build bool
}

// privateTmp gives a unit a /tmp of its own. A unit with a shared /tmp gets the session's folder in its place.
const privateTmp = "PrivateTmp=yes"

// hardening is the sandbox of every unit.
var hardening = []string{
	"NoNewPrivileges=yes", "ProtectSystem=strict", "ProtectHome=yes", privateTmp, "PrivateDevices=yes",
	"ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes", "ProtectControlGroups=yes",
	"ProtectClock=yes", "ProtectHostname=yes", "ProtectProc=invisible", "ProcSubset=pid", "RestrictSUIDSGID=yes",
	"RestrictRealtime=yes", "RestrictNamespaces=yes", "LockPersonality=yes", "SystemCallArchitectures=native",
	"CapabilityBoundingSet=", "AmbientCapabilities=", "UMask=0007", "KillMode=control-group",
}

// UnitArgs gives the arguments of systemd-run for a unit. The state folder is an empty tmpfs in the unit, with the
// session folder bound in, writable, and the read-only folders bound in when they exist.
func UnitArgs(u UnitSpec) []string {
	args := []string{
		"--pipe", "--quiet", "--collect", "--service-type=exec", "--unit=" + u.Unit, "--slice=" + Slice,
		"--working-directory=" + u.Workdir,
		"--property=User=" + u.User, "--property=Group=" + u.Group,
		"--property=TemporaryFileSystem=" + u.StateDir, "--property=BindPaths=" + u.SessionDir,
		"--property=ReadWritePaths=" + u.SessionDir,
	}
	for _, p := range u.Writable {
		args = append(args, "--property=BindPaths="+p, "--property=ReadWritePaths="+p)
	}
	for _, p := range u.ReadOnly {
		args = append(args, "--property=BindReadOnlyPaths=-"+p)
	}
	for _, p := range u.Locked {
		args = append(args, "--property=ReadOnlyPaths=-"+p)
	}
	for _, h := range hardening {
		if h == privateTmp && u.Tmp != "" {
			args = append(args, "--property=BindPaths="+u.Tmp+":/tmp", "--property=BindPaths="+u.Tmp+":/var/tmp")
			continue
		}
		args = append(args, "--property="+h)
	}
	if u.Build {
		args[0] = "--wait"
		args = append(args, "--property=PrivateNetwork=yes")
	}
	if u.Limits.MemoryMax > 0 {
		args = append(args, "--property=MemoryMax="+strconv.FormatInt(u.Limits.MemoryMax, 10))
	}
	if u.Limits.TasksMax > 0 {
		args = append(args, "--property=TasksMax="+strconv.FormatInt(u.Limits.TasksMax, 10))
	}
	if u.Grace > 0 {
		args = append(args, "--property=TimeoutStopSec="+strconv.FormatInt(int64(u.Grace/time.Millisecond), 10)+"ms")
	}
	for _, kv := range slices.Sorted(slices.Values(u.Env)) {
		args = append(args, "--setenv="+kv)
	}
	return append(append(args, "--"), u.Command...)
}

// logWriter logs each line that systemd-run writes to standard error.
type logWriter struct {
	log  *slog.Logger
	unit string
}

func (w *logWriter) Write(p []byte) (int, error) {
	for line := range strings.Lines(string(p)) {
		if line = strings.TrimSpace(line); line != "" {
			w.log.Info("unit stderr", "unit", w.unit, "line", line)
		}
	}
	return len(p), nil
}

// Listen makes the runner's socket, readable and writable by the owner and SocketGroup only. The listener gives only
// the connections of the user with the ID peer: SocketUser's.
func Listen(ctx context.Context, cfg Config, peer int, chownGroup func(path string) error) (net.Listener, error) {
	if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("old socket: %w", err)
	}
	var lc net.ListenConfig
	inner, err := lc.Listen(ctx, "unix", cfg.Socket)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	l := &peerListener{Listener: inner, uid: peer}
	err = os.Chmod(cfg.Socket, 0o660) //nolint:gosec // G302: the socket group must connect.
	if err == nil && chownGroup != nil {
		err = chownGroup(cfg.Socket)
	}
	if err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("socket mode: %w", err)
	}
	return l, nil
}

// cap gives the kind's limits, the cap of each unit of it.
func (k Kind) cap() (Limits, error) { return ParseLimits(k.MemoryMax, k.TasksMax) }
