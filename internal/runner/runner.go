// Package runner starts each session's server as a transient systemd unit (docs/design.md, section 6.5). The runner
// runs as root and listens on a unix socket that only the gateway's group may reach. The gateway asks it to spawn
// a server, and the connection then carries the server's standard input and output. The unit's user, limits and
// mounts come from the runner's own config, never from the request: the unit sees its own session folder and the
// project's samples, and nothing else of the state folder.
package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Ops of a Request.
const (
	OpSpawn  = "spawn"
	OpSignal = "signal"
	// OpBind makes a path in a live session's unit read only, or writable again (docs/design.md, section 9.4).
	OpBind = "bind"
	// OpPing asks the runner to answer and do nothing else. The gateway's readiness probe sends it.
	OpPing = "ping"
)

// Request is the first line that the gateway sends on a connection, as JSON.
type Request struct {
	Op string `json:"op"`
	// Kind names the kind, for the unit's user and limits.
	Kind string `json:"kind"`
	// Project and Session name the session folder. A probe has no project: its folder is the kind's probe folder.
	Project string `json:"project,omitempty"`
	Session string `json:"session,omitempty"`
	Probe   bool   `json:"probe,omitempty"`
	// Endpoint names the kind's endpoint that a probe runs, for the unit's name. The probe of the project's own
	// endpoint has none.
	Endpoint string `json:"endpoint,omitempty"`
	// Builder names the builder of a build: BuilderCache or BuilderView. Session is the build's id, and its folder is
	// the project's cache/.build/<id>. The unit has no network.
	Builder string `json:"builder,omitempty"`
	// Vars are the values of a build's templates, by VarSample, VarName, VarSHA256 and VarCommit. The runner checks
	// each one.
	Vars map[string]string `json:"vars,omitempty"`
	// Workdir is a session's working folder, in its session folder. "" is the session folder's work.
	Workdir string `json:"workdir,omitempty"`
	// Client is the name of the session's client, for SWITCHBOARD_CLIENT.
	Client string `json:"client,omitempty"`
	// Grace is how long systemd waits after SIGTERM before SIGKILL, when the runner stops the unit.
	Grace time.Duration `json:"grace,omitempty"`
	// Locked are paths in the working folder that the server sees read only from its start, such as the units it does not hold.
	Locked []string `json:"locked,omitempty"`
	// Unit and Signal are for OpSignal. Signal is TERM or KILL.
	Unit   string `json:"unit,omitempty"`
	Signal string `json:"signal,omitempty"`
	// Path and ReadOnly are for OpBind, with Unit.
	Path     string `json:"path,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	// Sidecar names a sidecar of the session or the probe. The spawn starts it in a unit of its own, with the same
	// user, limits and folders as the server, and the connection carries its standard input and output.
	Sidecar string `json:"sidecar,omitempty"`
	// Limits are limits below the kind's cap, for a session's server or sidecar. A field of 0 takes the cap.
	Limits Limits `json:"limits,omitzero"`
}

// Response is the runner's answer, one line of JSON. After a spawn that worked, the connection carries the
// server's standard input and output.
type Response struct {
	Unit  string `json:"unit,omitempty"`
	Error string `json:"error,omitempty"`
	// Exit is the build's exit code, in a second line after a build ends. -1 means it did not exit by itself.
	Exit *int `json:"exit,omitempty"`
}

// shortName is a name of a sidecar or an endpoint, as a pattern.
const shortName = `[a-z0-9][a-z0-9-]{0,31}`

// maxLine is the longest request or response line.
const maxLine = 1 << 20

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	sessionRE = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	sidecarRE = regexp.MustCompile("^" + shortName + "$")
	unitRE    = regexp.MustCompile(`^switchboard-[a-z0-9_-]+\.service$`)
)

// Build asks the runner at socket to run a build, and waits until it ends. It gives the build's exit code. When ctx
// ends first, Build kills the unit.
func Build(ctx context.Context, socket string, req Request) (int, error) {
	req.Op = OpSpawn
	c, resp, err := roundTrip(ctx, socket, req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = Signal(context.WithoutCancel(ctx), socket, resp.Unit, "KILL") })
	defer stop()
	line, err := readLine(c)
	if err != nil {
		return 0, errors.Join(context.Cause(ctx), fmt.Errorf("the build ended without a report: %w", err))
	}
	var end Response
	if err := json.Unmarshal(line, &end); err != nil || end.Exit == nil {
		return 0, fmt.Errorf("the build's report %q is not valid", line)
	}
	return *end.Exit, nil
}

// Signals that OpSignal may send.
var Signals = []string{"TERM", "KILL"}

// Spawn asks the runner at socket to start a server. On success, conn carries the server's standard input and
// output: close its write side to close the server's input. Closing conn does not stop the unit: use Signal.
func Spawn(ctx context.Context, socket string, req Request) (conn *net.UnixConn, unit string, err error) {
	req.Op = OpSpawn
	c, resp, err := roundTrip(ctx, socket, req)
	if err != nil {
		return nil, "", err
	}
	return c, resp.Unit, nil
}

// Ping asks the runner at socket to answer. It gives nil when the runner answers without an error.
func Ping(ctx context.Context, socket string) error { return ask(ctx, socket, Request{Op: OpPing}) }

// Signal asks the runner to send a signal to a unit that it started.
func Signal(ctx context.Context, socket, unit, signal string) error {
	return ask(ctx, socket, Request{Op: OpSignal, Unit: unit, Signal: signal})
}

// ask sends a request that has nothing after its answer.
func ask(ctx context.Context, socket string, req Request) error {
	c, _, err := roundTrip(ctx, socket, req)
	if err != nil {
		return err
	}
	return c.Close()
}

func roundTrip(ctx context.Context, socket string, req Request) (*net.UnixConn, Response, error) {
	var d net.Dialer
	nc, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, Response{}, fmt.Errorf("runner: %w", err)
	}
	c, ok := nc.(*net.UnixConn)
	if !ok {
		_ = nc.Close()
		return nil, Response{}, errors.New("runner: not a unix socket")
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	resp, err := exchange(c, req)
	_ = c.SetDeadline(time.Time{})
	if err == nil && resp.Error != "" {
		err = errors.New(resp.Error)
	}
	if err != nil {
		_ = c.Close()
		return nil, Response{}, fmt.Errorf("runner: %w", err)
	}
	return c, resp, nil
}

func exchange(c net.Conn, req Request) (Response, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	if _, err := c.Write(append(b, '\n')); err != nil {
		return Response{}, err
	}
	line, err := readLine(c)
	if err != nil {
		return Response{}, err
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return Response{}, fmt.Errorf("answer: %w", err)
	}
	return resp, nil
}

// readLine reads one line a byte at a time, so it never reads past the line: the server's output follows it.
func readLine(r io.Reader) ([]byte, error) {
	var line []byte
	var b [1]byte
	for len(line) < maxLine {
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, err
		}
		if b[0] == '\n' {
			return line, nil
		}
		line = append(line, b[0])
	}
	return nil, errors.New("line too long")
}

// check refuses a request that is not well formed. It does not look at the file system.
func (r *Request) check() error {
	switch r.Op {
	case OpSignal:
		if !unitRE.MatchString(r.Unit) || !slices.Contains(Signals, r.Signal) {
			return errors.New("signal: a switchboard unit and TERM or KILL are required")
		}
		return nil
	case OpBind:
		if !unitRE.MatchString(r.Unit) || !clean(r.Path) {
			return errors.New("bind: a switchboard unit and a clean absolute path are required")
		}
		return nil
	case OpSpawn:
		return r.checkSpawn()
	case OpPing:
		return nil
	default:
		return fmt.Errorf("op %q is not known", r.Op)
	}
}

// checkSpawn refuses a spawn that is not well formed.
func (r *Request) checkSpawn() error {
	for _, p := range r.Locked {
		if !clean(p) {
			return fmt.Errorf("locked path %q is not clean and absolute", p)
		}
	}
	if !nameRE.MatchString(r.Kind) {
		return fmt.Errorf("kind %q is not a name", r.Kind)
	}
	if !r.Probe && (!nameRE.MatchString(r.Project) || !sessionRE.MatchString(r.Session)) {
		return errors.New("a project and a session id are required")
	}
	build := r.Builder != ""
	switch {
	case build && r.Builder != BuilderCache && r.Builder != BuilderView:
		return fmt.Errorf("builder %q is not known", r.Builder)
	case r.Probe && build:
		return errors.New("a request is a probe or a build, not both")
	case r.Endpoint != "" && (build || !sidecarRE.MatchString(r.Endpoint)):
		return fmt.Errorf("endpoint %q is not a name, or the request is a build", r.Endpoint)
	case r.Sidecar != "" && (build || !sidecarRE.MatchString(r.Sidecar)):
		return fmt.Errorf("sidecar %q is not a name, or the request is a build", r.Sidecar)
	case r.Workdir != "" && (r.Probe || build || !clean(r.Workdir)):
		return errors.New("only a session may name a working folder, and it must be clean and absolute")
	case len(r.Client) > maxClient || strings.ContainsFunc(r.Client, unicode.IsControl):
		return errors.New("the client's name is too long, or holds a control character")
	case len(r.Vars) > 0 && !build:
		return errors.New("only a build has vars")
	}
	return nil
}

// clean reports whether p is an absolute path in its shortest form, on one line.
func clean(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsAny(p, "\n\x00")
}

// SessionUnit is the unit of a session's server.
func SessionUnit(session string) string {
	return "switchboard-" + strings.ToLower(session) + ".service"
}

// Bind asks the runner to make path read only in a live session's unit, or writable again.
func Bind(ctx context.Context, socket, unit, path string, readOnly bool) error {
	return ask(ctx, socket, Request{Op: OpBind, Unit: unit, Path: path, ReadOnly: readOnly})
}

// SidecarUnit is the unit of a session's sidecar.
func SidecarUnit(session, name string) string {
	return "switchboard-sidecar-" + strings.ToLower(session) + "-" + name + ".service"
}

// SocketDir is the folder of a session's sidecar sockets in the state folder, or of the probe's with the session
// "probe". The runner binds it into each unit of the session, so the server and the sidecars reach the sockets.
func SocketDir(stateDir, session string) string { return filepath.Join(stateDir, "sock", session) }

// TmpDir is the private /tmp that a session's server and sidecars share, in the session's socket folder. The gateway
// makes it only for a kind with sharedTmp.
func TmpDir(stateDir, session string) string {
	return filepath.Join(SocketDir(stateDir, session), "tmp")
}

// unitName is the unit of a request: switchboard-<session>.service, switchboard-probe-<kind>.service,
// switchboard-build-<id>.service, or for a sidecar switchboard-sidecar-<session>-<name>.service and
// switchboard-sidecar-probe-<kind>-<name>.service. The probe of an endpoint adds _<endpoint> to the kind: no kind
// name has a "_", so it cannot be the name of another kind's probe.
func (r *Request) unitName() string {
	probe := r.Kind
	if r.Endpoint != "" {
		probe += "_" + r.Endpoint
	}
	if r.Sidecar != "" && r.Probe {
		return "switchboard-sidecar-probe-" + probe + "-" + r.Sidecar + ".service"
	}
	if r.Sidecar != "" {
		return SidecarUnit(r.Session, r.Sidecar)
	}
	if r.Probe {
		return "switchboard-probe-" + probe + ".service"
	}
	if r.Builder != "" {
		return "switchboard-build-" + strings.ToLower(r.Session) + ".service"
	}
	return SessionUnit(r.Session)
}

// writeResponse writes one answer line.
func writeResponse(w *bufio.Writer, resp Response) error {
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return err
	}
	return w.Flush()
}
