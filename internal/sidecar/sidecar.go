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
)

// Spec is one sidecar to start.
type Spec struct {
	Name string
	Path string
	Args []string
	Env  []string
	Dir  string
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

type proc struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	err  error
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

// Start starts each sidecar in order and waits for its socket when it should. When one fails, Start stops the ones
// that run, so it leaves no process behind.
func Start(ctx context.Context, specs []Spec, grace time.Duration) (*Group, error) {
	g := &Group{}
	for _, s := range specs {
		p, err := start(s)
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

func start(s Spec) (*proc, error) {
	// An old socket from a crash would make the wait end at once, or make the sidecar fail to listen.
	if s.Socket != "" {
		if err := os.Remove(s.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("old socket: %w", err)
		}
	}
	//nolint:gosec,noctx // G204: the command comes from the gateway's config, never from a client. The sidecar outlives any request: Stop ends it.
	cmd := exec.Command(s.Path, s.Args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = s.Dir, s.Env, s.Stderr, s.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	p := &proc{name: s.Name, cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// waitSocket waits until the socket takes a connection, the process exits, ctx ends or timeout passes.
func (p *proc) waitSocket(ctx context.Context, path string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	var d net.Dialer
	for {
		if c, err := d.DialContext(ctx, "unix", path); err == nil {
			_ = c.Close()
			return nil
		}
		select {
		case <-p.done:
			return fmt.Errorf("it exited before it listened on its socket: %w", exitErr(p.err))
		case <-ctx.Done():
			return fmt.Errorf("no socket at %s: %w", path, context.Cause(ctx))
		case <-tick.C:
		}
	}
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
	case <-p.done:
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
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-p.done:
		return
	case <-time.After(grace):
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	<-p.done
}
