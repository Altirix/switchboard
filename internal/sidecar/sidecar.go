// Package sidecar runs the extra processes of a session: the sidecars of the sidecars capability (docs/design.md,
// sections 3 and 14c). They start before the server, in the order of their names. Each one may wait until it
// listens on its socket. They stop after the server.
package sidecar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
)

// Spec is one sidecar to start.
type Spec struct {
	Name string
	Path string
	Args []string
	// Env is the whole environment of the sidecar. Nothing comes from the gateway's own environment.
	Env []string
	Dir string
	// Socket is the path of the socket that the sidecar listens on. When WaitSocket is set, Start waits until it
	// takes a connection.
	Socket     string
	WaitSocket bool
	// Timeout bounds the wait for the socket.
	Timeout time.Duration
	Stderr  io.Writer
}

// pollEvery is how often Start looks for the socket.
const pollEvery = 20 * time.Millisecond

// Process is a sidecar that runs.
type Process interface {
	// Done is closed when the sidecar has exited.
	Done() <-chan struct{}
	// Err is why it exited, once Done is closed.
	Err() error
	// Signal sends SIGTERM, or SIGKILL when kill is set, to the sidecar and its children.
	Signal(kill bool)
}

// Starter starts one sidecar.
type Starter func(ctx context.Context, s Spec) (Process, error)

type proc struct {
	name string
	Process
}

// local is a sidecar that is a child process of the gateway, in a process group of its own.
type local struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func (l *local) Done() <-chan struct{} { return l.done }
func (l *local) Err() error            { return l.err }

func (l *local) Signal(kill bool) {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(-l.cmd.Process.Pid, sig)
}

// Group is the running sidecars of one session.
type Group struct {
	procs []*proc
}

// Status is the state of one sidecar.
type Status struct {
	Name    string `json:"name"`
	Running bool   `json:"running"`
}

// Start starts each sidecar in order with start, or as a child process when start is nil, and waits for its socket
// when it should. When one fails, Start stops the ones that run, so it leaves no process behind.
func Start(ctx context.Context, specs []Spec, grace time.Duration, start Starter) (*Group, error) {
	if start == nil {
		start = Local
	}
	g := &Group{}
	for _, s := range specs {
		p, err := startOne(ctx, s, start)
		if err == nil {
			g.procs = append(g.procs, p)
			if s.WaitSocket {
				err = p.waitSocket(ctx, s.Socket, s.Timeout)
			}
		}
		if err != nil {
			g.Stop(grace)
			return nil, fmt.Errorf("sidecar %s: %w", s.Name, err)
		}
	}
	return g, nil
}

func startOne(ctx context.Context, s Spec, start Starter) (*proc, error) {
	// An old socket from a crash would make the wait end at once, or make the sidecar fail to listen.
	if s.Socket != "" {
		if err := os.Remove(s.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("old socket: %w", err)
		}
	}
	p, err := start(ctx, s)
	if err != nil {
		return nil, err
	}
	return &proc{name: s.Name, Process: p}, nil
}

// Local starts a sidecar as a child process of the gateway.
func Local(_ context.Context, s Spec) (Process, error) {
	// The command comes from the gateway's config, never from a client. The sidecar outlives any request, so no
	// context ends it: Stop does. The sidecar gets s.Env only, not the gateway's environment with its secrets.
	cmd := guard.Detached(s.Env, s.Path, s.Args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = s.Dir, s.Stderr, s.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A process that the sidecar leaves behind, in a session of its own, may hold the output open: the sidecar is
	// done all the same, this long after it exits.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	l := &local{cmd: cmd, done: make(chan struct{})}
	go func() {
		l.err = cmd.Wait()
		close(l.done)
	}()
	return l, nil
}

// waitSocket waits until the socket takes a connection, the process exits, ctx ends or timeout passes.
func (p *proc) waitSocket(ctx context.Context, path string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		if c, err := Dial(ctx, path); err == nil {
			_ = c.Close()
			return nil
		}
		select {
		case <-p.Done():
			return fmt.Errorf("it exited before it listened on its socket: %w", exitErr(p.Err()))
		case <-ctx.Done():
			return fmt.Errorf("no socket at %s: %w", path, context.Cause(ctx))
		case <-tick.C:
		}
	}
}

// oPath is O_PATH of Linux: it opens the file itself, not what is behind it.
const oPath = 0x200000

// Dial connects to a sidecar's socket. The processes of the session can write in the socket's folder, and the caller
// may be root. So Dial opens the file without following a link, checks that it is a socket, and connects to the file
// that it opened: a link that takes its place, before or after the check, leads to no other socket of the host.
func Dial(ctx context.Context, path string) (net.Conn, error) {
	fd, err := syscall.Open(path, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = syscall.Close(fd) }()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFSOCK {
		return nil, fmt.Errorf("%s is not a socket", path)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", fd))
}

func exitErr(err error) error {
	if err == nil {
		return errors.New("exit status 0")
	}
	return err
}

// Alive reports whether every sidecar of the group runs.
func (g *Group) Alive() bool {
	for _, p := range g.procs {
		if !p.running() {
			return false
		}
	}
	return true
}

// Status gives the state of each sidecar.
func (g *Group) Status() []Status {
	out := make([]Status, 0, len(g.procs))
	for _, p := range g.procs {
		out = append(out, Status{Name: p.name, Running: p.running()})
	}
	return out
}

func (p *proc) running() bool {
	select {
	case <-p.Done():
		return false
	default:
		return true
	}
}

// Stop ends the sidecars in the reverse order of their start. Each gets SIGTERM to its process group, then SIGKILL
// after grace. Stop returns when all have exited.
func (g *Group) Stop(grace time.Duration) {
	for i := len(g.procs) - 1; i >= 0; i-- {
		g.procs[i].stop(grace)
	}
}

func (p *proc) stop(grace time.Duration) {
	if !p.running() {
		return
	}
	p.Signal(false)
	select {
	case <-p.Done():
		return
	case <-time.After(grace):
	}
	p.Signal(true)
	<-p.Done()
}
