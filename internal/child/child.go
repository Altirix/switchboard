// Package child runs one MCP server as a child process and speaks JSON-RPC to it over stdio, one message a line
// (docs/design.md, sections 6.1 and 6.2).
//
// The gateway gives each call to the child a new numeric id, so ids from many sources never collide. The caller
// maps the child id back to the id of its own client.
package child

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// DefaultMaxMessage is the largest line that the child may write: 16 MiB.
const DefaultMaxMessage = 16 << 20

// DefaultWriteTimeout is how long one write to the child's input may take. A child that reads nothing for this
// long is deaf: Send kills it.
const DefaultWriteTimeout = 30 * time.Second

// ErrExited is returned for calls that wait when the child exits.
var ErrExited = errors.New("child: the server process exited")

// Spec says how to start the child.
type Spec struct {
	Path string
	Args []string
	Dir  string
	// Env is the whole environment of the child. Nothing comes from the gateway's own environment.
	Env []string
	// Stderr gets the child's standard error. Nil drops it.
	Stderr io.Writer
	// MaxMessage is the largest line from the child. Zero means DefaultMaxMessage.
	MaxMessage int
	// WriteTimeout is the longest time of one write to the child. Zero means DefaultWriteTimeout.
	WriteTimeout time.Duration
	// OnMessage gets each notification and request from the child. It runs on the read loop: do not block in it.
	OnMessage func(jsonrpc.Message)
	// OnBadLine gets each line that is not a JSON-RPC message. Nil drops it.
	OnBadLine func(line []byte)
}

// Input is the child's standard input: a pipe or a socket, which take a write deadline.
type Input interface {
	io.Writer
	SetWriteDeadline(t time.Time) error
}

// Backend is how a child runs: a local process, or a unit that the runner started (docs/design.md, section 6.5).
type Backend interface {
	// CloseInput closes the child's standard input.
	CloseInput() error
	// Terminate asks the child to stop: SIGTERM to its process group or unit.
	Terminate()
	// Kill ends the child at once.
	Kill()
	// Wait waits for the child to exit, after its output has ended, and gives its exit error.
	Wait() error
}

// Process is one running child.
type Process struct {
	backend Backend
	spec    Spec

	// writing holds one token: the right to write to stdin. A channel, not a mutex, so a writer can stop waiting.
	writing chan struct{}
	stdin   Input

	mu      sync.Mutex
	nextID  int64
	pending map[string]chan jsonrpc.Message
	exited  bool

	done    chan struct{}
	waitErr error
}

// Start starts the child in its own process group.
func Start(spec Spec) (*Process, error) {
	spec.MaxMessage = cmp.Or(spec.MaxMessage, DefaultMaxMessage)
	spec.WriteTimeout = cmp.Or(spec.WriteTimeout, DefaultWriteTimeout)
	//nolint:gosec,noctx // G204: the command comes from the gateway's config, never from a client. The child outlives any request, so no context ends it: Stop does.
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = append([]string{}, spec.Env...) // Never nil: a nil Env gives the child the gateway's environment.
	cmd.Stderr = spec.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// An os.Pipe, not cmd.StdinPipe: the write end must take a write deadline (see Send).
	stdinR, stdin, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("child: stdin: %w", err)
	}
	cmd.Stdin = stdinR
	// A process that the child leaves behind, in a session of its own, may hold the standard error open: Wait does
	// not wait for it longer than this.
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	_ = stdinR.Close() // The child has its own copy now.
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("child: start %s: %w", spec.Path, err)
	}
	return Attach(&local{cmd: cmd, stdin: stdin, stdout: stdout}, stdin, stdout, spec), nil
}

// Attach speaks to a child that runs elsewhere: in through stdin, out through stdout. Spec's Path, Args, Dir, Env
// and Stderr are not used.
func Attach(b Backend, stdin Input, stdout io.Reader, spec Spec) *Process {
	spec.MaxMessage = cmp.Or(spec.MaxMessage, DefaultMaxMessage)
	spec.WriteTimeout = cmp.Or(spec.WriteTimeout, DefaultWriteTimeout)
	p := &Process{
		backend: b, spec: spec, stdin: stdin, writing: make(chan struct{}, 1), pending: map[string]chan jsonrpc.Message{},
		done: make(chan struct{}),
	}
	go p.readLoop(stdout)
	return p
}

// local is a child process of the gateway, in its own process group.
type local struct {
	cmd    *exec.Cmd
	stdin  *os.File
	stdout io.Closer
}

func (l *local) CloseInput() error { return l.stdin.Close() }
func (l *local) Terminate()        { _ = syscall.Kill(-l.cmd.Process.Pid, syscall.SIGTERM) }
func (l *local) Wait() error       { return l.cmd.Wait() }

// Kill ends the process group, and the output with it: a process that left the group may still hold the output open,
// and the read of it must end.
func (l *local) Kill() {
	_ = syscall.Kill(-l.cmd.Process.Pid, syscall.SIGKILL)
	_ = l.stdout.Close()
}

func (p *Process) readLoop(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), p.spec.MaxMessage)
	for sc.Scan() {
		p.handleLine(sc.Bytes())
	}
	// A line over the limit ends the scan. The child is then of no use: stop it.
	if sc.Err() != nil {
		p.kill()
	}
	_, _ = io.Copy(io.Discard, stdout)
	err := p.backend.Wait()
	p.mu.Lock()
	p.waitErr = err
	p.exited = true
	waiting := p.pending
	p.pending = map[string]chan jsonrpc.Message{}
	p.mu.Unlock()
	for _, ch := range waiting {
		close(ch)
	}
	close(p.done)
}

func (p *Process) handleLine(line []byte) {
	msgs, batch, err := jsonrpc.Parse(line)
	if err != nil || batch {
		p.badLine(line)
		return
	}
	m := msgs[0]
	switch m.Kind() {
	case jsonrpc.Response:
		key := jsonrpc.IDKey(m.ID)
		p.mu.Lock()
		ch, ok := p.pending[key]
		delete(p.pending, key)
		p.mu.Unlock()
		if ok {
			ch <- m
		}
	case jsonrpc.Request, jsonrpc.Notification:
		if p.spec.OnMessage != nil {
			p.spec.OnMessage(m)
		}
	default:
		p.badLine(line)
	}
}

func (p *Process) badLine(line []byte) {
	if p.spec.OnBadLine != nil {
		p.spec.OnBadLine(append([]byte(nil), line...))
	}
}

// ErrDeaf is returned when a write to the child takes longer than WriteTimeout. Send then kills the child.
var ErrDeaf = errors.New("child: the server process does not read its input")

// Send writes one message to the child. It stops when ctx ends, and when the write takes longer than WriteTimeout.
// A write that stops after it started may leave a broken line in the child's input, and a child that reads nothing
// for WriteTimeout is deaf: in both cases Send kills the child, so the caller sees it exit. When ctx ends before the
// write starts, nothing goes out and the child lives.
func (p *Process) Send(ctx context.Context, m jsonrpc.Message) error {
	b, err := jsonrpc.Encode([]jsonrpc.Message{m}, false)
	if err != nil {
		return err
	}
	select {
	case p.writing <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("child: write: %w", context.Cause(ctx))
	case <-p.done:
		return ErrExited
	}
	defer func() { <-p.writing }()
	if ctx.Err() != nil {
		return fmt.Errorf("child: write: %w", context.Cause(ctx))
	}
	_ = p.stdin.SetWriteDeadline(time.Now().Add(p.spec.WriteTimeout))
	// An end of ctx moves the deadline to the past, which stops the write at once.
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		_ = p.stdin.SetWriteDeadline(time.Unix(1, 0))
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
	}()
	_, err = p.stdin.Write(append(b, '\n'))
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, os.ErrDeadlineExceeded):
		// The child closed its input, or Stop closed it: nothing to kill.
		return fmt.Errorf("child: write: %w", err)
	}
	// The write stopped while it waited for the child: part of the line may be in its input, so the child is no use.
	p.kill()
	if ctx.Err() != nil {
		return fmt.Errorf("child: the write did not finish, so the server process was killed: %w", context.Cause(ctx))
	}
	return ErrDeaf
}

// Begin sends a request with a new id and returns the id and a channel for the response. The channel is closed
// without a value when the child exits first.
func (p *Process) Begin(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, <-chan jsonrpc.Message, error) {
	ch := make(chan jsonrpc.Message, 1)
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return nil, nil, ErrExited
	}
	p.nextID++
	req := jsonrpc.NewRequest(p.nextID, method, params)
	p.pending[jsonrpc.IDKey(req.ID)] = ch
	p.mu.Unlock()
	if err := p.Send(ctx, req); err != nil {
		p.forget(req.ID)
		return nil, nil, err
	}
	return req.ID, ch, nil
}

func (p *Process) forget(id json.RawMessage) {
	p.mu.Lock()
	delete(p.pending, jsonrpc.IDKey(id))
	p.mu.Unlock()
}

// Call sends a request and waits for the response. When ctx ends first, Call tells the child that the request is
// cancelled and returns the context's error.
func (p *Process) Call(ctx context.Context, method string, params json.RawMessage) (jsonrpc.Message, error) {
	id, ch, err := p.Begin(ctx, method, params)
	if err != nil {
		return jsonrpc.Message{}, err
	}
	select {
	case m, ok := <-ch:
		if !ok {
			return jsonrpc.Message{}, ErrExited
		}
		return m, nil
	case <-ctx.Done():
		_ = p.Abandon(ctx, id, "the client stopped waiting")
		return jsonrpc.Message{}, fmt.Errorf("child: %s: %w", method, ctx.Err())
	}
}

// Abandon stops waiting for a request from Begin and sends notifications/cancelled for it. A late response is
// dropped. The notification goes out in the background, so a child that does not read cannot delay the caller. It
// does not stop when ctx ends: ctx has often ended already.
func (p *Process) Abandon(ctx context.Context, id json.RawMessage, reason string) error {
	p.forget(id)
	params, err := json.Marshal(map[string]any{"requestId": id, "reason": reason})
	if err != nil {
		return fmt.Errorf("child: cancel: %w", err)
	}
	ctx = context.WithoutCancel(ctx)
	go func() { _ = p.Send(ctx, jsonrpc.NewNotification("notifications/cancelled", params)) }()
	return nil
}

// Done is closed when the child has exited and every waiting call has ended.
func (p *Process) Done() <-chan struct{} { return p.done }

// Err is the exit error, or nil for a clean exit. It is valid after Done is closed.
func (p *Process) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

// Stop ends the child in three steps, as MCP's stdio transport asks (docs/design.md, section 5.5). It closes the
// child's input and waits up to grace. Then it sends SIGTERM to the process group and waits up to grace again.
// Then it sends SIGKILL. Stop returns when the child has exited.
func (p *Process) Stop(grace time.Duration) {
	_ = p.backend.CloseInput()
	if p.waitFor(grace) {
		return
	}
	p.backend.Terminate()
	if p.waitFor(grace) {
		return
	}
	p.kill()
	<-p.done
}

// waitFor reports whether the child exits within d.
func (p *Process) waitFor(d time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(d):
		return false
	}
}

func (p *Process) kill() { p.backend.Kill() }
