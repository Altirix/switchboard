// Package child runs one MCP server as a child process and speaks JSON-RPC to it over stdio, one message a line
// (docs/design.md, sections 6.1 and 6.2).
//
// The gateway gives each call to the child a new numeric id, so ids from many sources never collide. The caller
// maps the child id back to the id of its own client.
package child

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// DefaultMaxMessage is the largest line that the child may write: 16 MiB.
const DefaultMaxMessage = 16 << 20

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
	// OnMessage gets each notification and request from the child. It runs on the read loop: do not block in it.
	OnMessage func(jsonrpc.Message)
	// OnBadLine gets each line that is not a JSON-RPC message. Nil drops it.
	OnBadLine func(line []byte)
}

// Process is one running child.
type Process struct {
	cmd  *exec.Cmd
	spec Spec

	writeMu sync.Mutex
	stdin   io.WriteCloser

	mu      sync.Mutex
	nextID  int64
	pending map[string]chan jsonrpc.Message
	exited  bool

	done    chan struct{}
	waitErr error
}

// Start starts the child in its own process group.
func Start(spec Spec) (*Process, error) {
	if spec.MaxMessage == 0 {
		spec.MaxMessage = DefaultMaxMessage
	}
	//nolint:gosec,noctx // G204: the command comes from the gateway's config, never from a client. The child outlives any request, so no context ends it: Stop does.
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.Stderr = spec.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("child: stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("child: stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("child: start %s: %w", spec.Path, err)
	}
	p := &Process{cmd: cmd, spec: spec, stdin: stdin, pending: map[string]chan jsonrpc.Message{}, done: make(chan struct{})}
	go p.readLoop(stdout)
	return p, nil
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
	err := p.cmd.Wait()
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
		p.mu.Lock()
		ch, ok := p.pending[jsonrpc.IDKey(m.ID)]
		delete(p.pending, jsonrpc.IDKey(m.ID))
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

// Send writes one message to the child.
func (p *Process) Send(m jsonrpc.Message) error {
	b, err := jsonrpc.Encode([]jsonrpc.Message{m}, false)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if _, err := p.stdin.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("child: write: %w", err)
	}
	return nil
}

// Begin sends a request with a new id and returns the id and a channel for the response. The channel is closed
// without a value when the child exits first.
func (p *Process) Begin(method string, params json.RawMessage) (json.RawMessage, <-chan jsonrpc.Message, error) {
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
	if err := p.Send(req); err != nil {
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
	id, ch, err := p.Begin(method, params)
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
		_ = p.Abandon(id, "the client stopped waiting")
		return jsonrpc.Message{}, fmt.Errorf("child: %s: %w", method, ctx.Err())
	}
}

// Abandon stops waiting for a request from Begin and sends notifications/cancelled for it. A late response is
// dropped.
func (p *Process) Abandon(id json.RawMessage, reason string) error {
	p.forget(id)
	return p.Cancel(id, reason)
}

// Cancel sends notifications/cancelled for a request that the child got from Begin.
func (p *Process) Cancel(id json.RawMessage, reason string) error {
	params, err := json.Marshal(map[string]any{"requestId": id, "reason": reason})
	if err != nil {
		return fmt.Errorf("child: cancel: %w", err)
	}
	return p.Send(jsonrpc.NewNotification("notifications/cancelled", params))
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
	_ = p.stdin.Close()
	if p.waitFor(grace) {
		return
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	if p.waitFor(grace) {
		return
	}
	p.kill()
	<-p.done
}

// waitFor reports whether the child exits within d.
func (p *Process) waitFor(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.done:
		return true
	case <-t.C:
		return false
	}
}

func (p *Process) kill() {
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
}
