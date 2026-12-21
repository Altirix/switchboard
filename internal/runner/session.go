package runner

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// This file is what the gateway and the runner share for a session's processes: the config of its sidecars, and the
// templates and variables that its server and sidecars get.

// Sidecar is how to start one sidecar. Its command, arguments and env values may hold the templates of the kind's
// server, and {sidecar.<name>.socket} of each sidecar.
type Sidecar struct {
	// Command is the sidecar's absolute path, then its arguments.
	Command []string `json:"command"`
	// Env is the whole environment of the sidecar. The SWITCHBOARD_ variables are added.
	Env map[string]string `json:"env,omitempty"`
	// Ready is ReadySocket (the default): the server starts when the sidecar takes a connection on its socket. With
	// ReadyStart, the server starts as soon as the sidecar has started.
	Ready string `json:"ready,omitempty"`
	// StartTimeout bounds the wait for the socket. The default is DefaultSidecarStartTimeout.
	StartTimeout conf.Duration `json:"startTimeout,omitempty"`
}

// The values of Sidecar.Ready.
const (
	ReadySocket = "socket"
	ReadyStart  = "start"
)

// DefaultSidecarStartTimeout is the default Sidecar.StartTimeout.
const DefaultSidecarStartTimeout = 60 * time.Second

// maxSocketPath is the longest path of a unix socket on Linux, without its final zero byte.
const maxSocketPath = 107

var shortNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ShortName reports whether name can name a sidecar or an endpoint. Such a name is one part of a path.
func ShortName(name string) bool { return shortNameRE.MatchString(name) }

// AbsCommand reports whether a command starts with an absolute path.
func AbsCommand(c []string) bool { return len(c) > 0 && filepath.IsAbs(c[0]) }

// CompleteSidecars checks a kind's sidecars and sets their defaults. session is the longest session id of the kind:
// the path of each socket in its folder must fit in a socket's address.
func CompleteSidecars(sidecars map[string]Sidecar, stateDir, session string) error {
	for name, sc := range sidecars {
		if err := sc.complete(name); err != nil {
			return err
		}
		if p := SocketPath(SocketDir(stateDir, session), name); len(p) > maxSocketPath {
			return fmt.Errorf("sidecar %s: its socket path %s is longer than %d bytes: use a shorter stateDir", name, p, maxSocketPath)
		}
		sidecars[name] = sc
	}
	return nil
}

func (sc *Sidecar) complete(name string) error {
	if !ShortName(name) {
		return fmt.Errorf("sidecar %q: use 1 to 32 of a-z, 0-9 and -, starting with a letter or digit", name)
	}
	sc.Ready = cmp.Or(sc.Ready, ReadySocket)
	sc.StartTimeout = cmp.Or(sc.StartTimeout, conf.Duration(DefaultSidecarStartTimeout))
	var err error
	switch {
	case !AbsCommand(sc.Command):
		err = errors.New("command must start with an absolute path")
	case sc.Ready != ReadySocket && sc.Ready != ReadyStart:
		err = fmt.Errorf("ready %q: use socket or start", sc.Ready)
	case sc.StartTimeout < 0:
		err = fmt.Errorf("startTimeout %s is below zero", sc.StartTimeout)
	}
	if err != nil {
		return fmt.Errorf("sidecar %s: %w", name, err)
	}
	return nil
}

// SocketPath is the path of a sidecar's socket in dir, the session's SocketDir.
func SocketPath(dir, name string) string { return filepath.Join(dir, name+".sock") }

// Session is what the processes of a session, or of a probe, learn about it.
type Session struct {
	ID, Project string
	// Endpoint is the session's named endpoint, or "".
	Endpoint string
	// Client is the client's name. A probe has none.
	Client        string
	Probe         bool
	Workdir, Home string
	// Samples is the project's samples folder, or "" when the processes cannot see it.
	Samples string
	// Sockets is the folder of the sockets of Sidecars.
	Sockets  string
	Sidecars map[string]Sidecar
}

// Expand gives the path, arguments and environment of a command of the session. The environment is the session's
// SWITCHBOARD_ variables, then the command's own env.
func (s *Session) Expand(command []string, env map[string]string) (argv, environ []string) {
	values := Values{"{session}": s.ID, "{project}": s.Project, "{workspace}": s.Workdir, "{home}": s.Home}
	vars := map[string]string{
		"SWITCHBOARD_SESSION": s.ID, "SWITCHBOARD_PROJECT": s.Project, "SWITCHBOARD_WORKDIR": s.Workdir, "SWITCHBOARD_HOME": s.Home,
	}
	if s.Samples != "" {
		vars["SWITCHBOARD_SAMPLES"] = s.Samples
	}
	if s.Endpoint != "" {
		vars["SWITCHBOARD_ENDPOINT"] = s.Endpoint
	}
	if s.Probe {
		vars["SWITCHBOARD_PROBE"] = "1"
	} else {
		vars["SWITCHBOARD_CLIENT"] = s.Client
	}
	for name := range s.Sidecars {
		socket := SocketPath(s.Sockets, name)
		values["{sidecar."+name+".socket}"], vars[SidecarVar(name)] = socket, socket
	}
	return Expand(command, env, values, vars)
}

// SidecarSpecs gives the session's sidecars, in the order of their names. They write their errors to stderr.
func (s *Session) SidecarSpecs(stderr io.Writer) []sidecar.Spec {
	specs := make([]sidecar.Spec, 0, len(s.Sidecars))
	for _, name := range slices.Sorted(maps.Keys(s.Sidecars)) {
		sc := s.Sidecars[name]
		argv, env := s.Expand(sc.Command, sc.Env)
		specs = append(specs, sidecar.Spec{
			Name: name, Path: argv[0], Args: argv[1:], Env: env, Dir: s.Workdir, Socket: SocketPath(s.Sockets, name),
			WaitSocket: sc.Ready == ReadySocket, Timeout: time.Duration(sc.StartTimeout),
			Stderr: stderr,
		})
	}
	return specs
}
