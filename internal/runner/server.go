package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config is the runner's config file. The NixOS module writes it.
type Config struct {
	// Socket is the path of the runner's unix socket.
	Socket string `json:"socket"`
	// SocketGroup may connect to the socket: the gateway's group.
	SocketGroup string `json:"socketGroup"`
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

// Kind is what the runner sets for each unit of a kind.
type Kind struct {
	// User runs the server. It must not be root.
	User string `json:"user"`
	// MemoryMax and TasksMax are the unit's limits, as systemd reads them, such as "2G" and "512".
	MemoryMax string `json:"memoryMax,omitempty"`
	TasksMax  string `json:"tasksMax,omitempty"`
}

// LoadConfig reads and checks a config file.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the command line of the service.
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return c, c.complete()
}

func (c *Config) complete() error {
	if !filepath.IsAbs(c.Socket) || !filepath.IsAbs(c.StateDir) || c.Group == "" {
		return errors.New("config: an absolute socket and stateDir, and a group, are required")
	}
	if c.SystemdRun == "" {
		c.SystemdRun = "systemd-run"
	}
	if c.Systemctl == "" {
		c.Systemctl = "systemctl"
	}
	if len(c.Kinds) == 0 {
		return errors.New("config: no kinds")
	}
	for name, k := range c.Kinds {
		if !nameRE.MatchString(name) || k.User == "" || k.User == "root" {
			return fmt.Errorf("config: kind %q needs a name and a user that is not root", name)
		}
	}
	return nil
}

// Server is the runner.
type Server struct {
	cfg Config
	log *slog.Logger

	mu sync.Mutex
	// units are the units that run now, so a signal goes only to a unit that this runner started.
	units map[string]bool
}

// NewServer makes a runner.
func NewServer(cfg Config, log *slog.Logger) *Server {
	return &Server{cfg: cfg, log: log, units: map[string]bool{}}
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
	if err == nil && req.Op == OpSignal {
		err = s.signal(req.Unit, req.Signal)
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
	s.run(uc, req.unitName(), args)
}

func (s *Server) answer(c net.Conn, resp Response, err error) {
	if err != nil {
		resp = Response{Error: err.Error()}
		s.log.Warn("request refused", "error", err.Error())
	}
	_ = writeResponse(bufio.NewWriter(c), resp)
}

// run starts systemd-run with the connection as its standard input and output, and waits for it.
func (s *Server) run(c *net.UnixConn, unit string, args []string) {
	defer func() { _ = c.Close() }()
	if !s.claim(unit) {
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
	//nolint:gosec,noctx // G204: the arguments come from the checked request and the runner's config. The unit outlives the request.
	cmd := exec.Command(s.cfg.SystemdRun, args...)
	cmd.Stderr = &logWriter{log: s.log, unit: unit}
	build := slices.Contains(args, "--wait")
	if !build {
		cmd.Stdin, cmd.Stdout = f, f
	}
	s.log.Info("unit start", "unit", unit)
	err = cmd.Run()
	s.log.Info("unit end", "unit", unit, "result", fmt.Sprint(err))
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

func (s *Server) claim(unit string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.units[unit] {
		return false
	}
	s.units[unit] = true
	return true
}

func (s *Server) unclaim(unit string) {
	s.mu.Lock()
	delete(s.units, unit)
	s.mu.Unlock()
}

func (s *Server) signal(unit, signal string) error {
	if !locked(&s.mu, func() bool { return s.units[unit] }) {
		return fmt.Errorf("unit %s was not started by this runner, or has ended", unit)
	}
	//nolint:gosec,noctx // G204: the unit and the signal are checked against fixed lists. systemctl kill returns at once.
	out, err := exec.Command(s.cfg.Systemctl, "kill", "--signal=SIG"+signal, "--", unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl kill: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func locked[T any](mu *sync.Mutex, f func() T) T {
	mu.Lock()
	defer mu.Unlock()
	return f()
}

// spawnArgs checks a spawn request against the config and the file system, and gives the arguments of
// systemd-run.
func (s *Server) spawnArgs(r *Request) ([]string, error) {
	k, ok := s.cfg.Kinds[r.Kind]
	if !ok {
		return nil, fmt.Errorf("kind %s is not in the runner's config", r.Kind)
	}
	project := filepath.Join(s.cfg.StateDir, "projects", r.Project)
	dir := filepath.Join(project, "sessions", r.Session)
	var ro []string
	switch {
	case r.Probe:
		dir = filepath.Join(s.cfg.StateDir, "probe", r.Kind)
	case r.Build:
		dir = BuildDir(project, r.Session)
		ro = append(ro, filepath.Join(project, "samples"))
	default:
		ro = append(ro, filepath.Join(project, "samples"), filepath.Join(project, "cache"))
	}
	if err := realDir(dir); err != nil {
		return nil, err
	}
	work := filepath.Clean(r.Dir)
	if work != dir && !strings.HasPrefix(work, dir+"/") {
		return nil, fmt.Errorf("dir %s is not inside the session folder", r.Dir)
	}
	if err := realDir(work); err != nil {
		return nil, err
	}
	return UnitArgs(UnitSpec{
		Unit: r.unitName(), User: k.User, Group: s.cfg.Group, MemoryMax: k.MemoryMax, TasksMax: k.TasksMax,
		StateDir: s.cfg.StateDir, SessionDir: dir, ReadOnly: ro, Workdir: work, Grace: r.Grace, Env: r.Env, Command: r.Command,
		Build: r.Build,
	}), nil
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
	Unit, User, Group, MemoryMax, TasksMax string
	StateDir, SessionDir, Workdir          string
	ReadOnly                               []string
	Grace                                  time.Duration
	Env, Command                           []string
	// Build runs the unit with --wait in place of --pipe, and gives it no network but loopback.
	Build bool
}

// hardening is the sandbox of every unit.
var hardening = []string{
	"NoNewPrivileges=yes", "ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes", "PrivateDevices=yes",
	"ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes", "ProtectControlGroups=yes",
	"ProtectClock=yes", "ProtectHostname=yes", "ProtectProc=invisible", "ProcSubset=pid", "RestrictSUIDSGID=yes",
	"RestrictRealtime=yes", "RestrictNamespaces=yes", "LockPersonality=yes", "SystemCallArchitectures=native",
	"CapabilityBoundingSet=", "AmbientCapabilities=", "UMask=0007", "KillMode=control-group",
}

// UnitArgs gives the arguments of systemd-run for a unit. The state folder is an empty tmpfs in the unit, with the
// session folder bound in, writable, and the read-only folders bound in when they exist.
func UnitArgs(u UnitSpec) []string {
	args := []string{
		"--pipe", "--quiet", "--collect", "--service-type=exec", "--unit=" + u.Unit, "--working-directory=" + u.Workdir,
		"--property=User=" + u.User, "--property=Group=" + u.Group,
		"--property=TemporaryFileSystem=" + u.StateDir, "--property=BindPaths=" + u.SessionDir,
		"--property=ReadWritePaths=" + u.SessionDir,
	}
	for _, p := range u.ReadOnly {
		args = append(args, "--property=BindReadOnlyPaths=-"+p)
	}
	for _, h := range hardening {
		args = append(args, "--property="+h)
	}
	if u.Build {
		args[0] = "--wait"
		args = append(args, "--property=PrivateNetwork=yes")
	}
	if u.MemoryMax != "" {
		args = append(args, "--property=MemoryMax="+u.MemoryMax)
	}
	if u.TasksMax != "" {
		args = append(args, "--property=TasksMax="+u.TasksMax)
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

// Listen makes the runner's socket, readable and writable by the owner and SocketGroup only.
func Listen(ctx context.Context, cfg Config, chownGroup func(path string) error) (net.Listener, error) {
	if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("old socket: %w", err)
	}
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "unix", cfg.Socket)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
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
