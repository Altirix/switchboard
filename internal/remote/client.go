package remote

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/logtext"
)

// This file is the gateway's side: it takes a runner's connection and calls the runner's API over it.

// ErrRefused is the cause of a runner that the gateway did not let in.
var ErrRefused = errors.New("runner refused")

// Accept reads a runner's Hello on a new connection, which TLS already protects when the gateway has a certificate.
// check decides whether the runner may come in; its error goes back to the runner. On success the connection
// carries HTTP/2 to the runner, and the Client calls it. The Hello that Accept gives has no token.
func Accept(ctx context.Context, c net.Conn, check func(Hello) error) (*Client, Hello, error) {
	br := bufio.NewReader(c)
	_ = c.SetDeadline(time.Now().Add(greetTimeout))
	var h Hello
	if err := readJSONLine(br, &h); err != nil {
		_ = c.Close()
		return nil, Hello{}, fmt.Errorf("greeting: %w", err)
	}
	err := check(h)
	h.Token = "" // The check has used it: the caller keeps the Hello, and must not keep the secret.
	if err != nil {
		_ = writeJSONLine(c, Welcome{Error: err.Error()})
		_ = c.Close()
		return nil, h, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	if err := writeJSONLine(c, Welcome{}); err != nil {
		_ = c.Close()
		return nil, h, fmt.Errorf("welcome: %w", err)
	}
	_ = c.SetDeadline(time.Time{})
	cc, done, err := clientLink(ctx, &bufConn{Conn: c, r: br})
	if err != nil {
		return nil, h, err
	}
	return &Client{cc: cc, done: done, local: c.LocalAddr(), remote: c.RemoteAddr()}, h, nil
}

// Client calls one runner's API over its connection.
type Client struct {
	cc   *http.ClientConn
	done <-chan struct{}
	// local and remote are the addresses of the connection.
	local, remote net.Addr
}

// Done is closed when the connection has ended.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close ends the connection.
func (c *Client) Close() error { return c.cc.Close() }

// callTimeout bounds a small call, such as a signal.
const callTimeout = 10 * time.Second

// call sends a small request and gives the response, or the runner's refusal as an error.
func (c *Client) call(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://runner"+path, rd)
	if err != nil {
		return nil, err
	}
	resp, err := c.cc.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		defer func() { _ = resp.Body.Close() }()
		return nil, refusal(resp)
	}
	return resp, nil
}

// refusal is the runner's answer to a request that it did not run. The runner wrote it: it is cut short, and has no
// line break that could forge a line of the gateway's log.
func refusal(resp *http.Response) error {
	b, _ := guard.ReadAll(resp.Body, 1024)
	return fmt.Errorf("runner: %s", logtext.Clean(strings.TrimSpace(string(b))))
}

// stream opens a stream at path. The header key holds v, a StartRequest or a ViewRequest, as JSON, and body is the
// request's body. ctx bounds the open only: after it, the stream lives until cancel.
func (c *Client) stream(ctx context.Context, path, key string, v any, body io.Reader) (*http.Response, context.CancelFunc, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}
	hdr, _ := json.Marshal(v) // A request of strings, numbers and bools: it does not fail.
	stream, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// A fixed method and address: it does not fail.
	req, _ := http.NewRequestWithContext(stream, http.MethodPost, "http://runner"+path, body)
	req.Header.Set(key, string(hdr))
	stop := context.AfterFunc(ctx, cancel)
	resp, err := c.cc.RoundTrip(req)
	if !stop() && err == nil {
		err = context.Cause(ctx)
	}
	if err == nil && resp.StatusCode != http.StatusOK {
		err = refusal(resp)
	}
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		cancel()
		return nil, nil, err
	}
	return resp, cancel, nil
}

// do sends a request, and reads the answer into out unless it is nil.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.call(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
		return fmt.Errorf("runner: the answer of %s: %w", path, err)
	}
	return nil
}

// Signal sends TERM or KILL to a unit that the runner started.
func (c *Client) Signal(ctx context.Context, unit, sig string) error {
	return c.do(ctx, http.MethodPost, PathSignal, SignalRequest{Unit: unit, Signal: sig}, nil)
}

// End stops a session's sidecars. With remove, the runner also deletes the session's folders.
func (c *Client) End(ctx context.Context, r EndRequest) error {
	return c.do(ctx, http.MethodPost, PathEnd, r, nil)
}

// Bind makes a path read only, or writable again, in each live unit of a session of a shared runner.
func (c *Client) Bind(ctx context.Context, r BindRequest) error {
	return c.do(ctx, http.MethodPost, PathBind, r, nil)
}

// Build runs a build on a shared runner, and gives the builder's exit code once it ends. When ctx ends first, the
// runner kills the build.
func (c *Client) Build(ctx context.Context, r BuildRequest) (int, error) {
	var res BuildResult
	err := c.do(ctx, http.MethodPost, PathBuild, r, &res)
	return res.Exit, err
}

// Usage reads the memory and CPU of a unit that the runner started.
func (c *Client) Usage(ctx context.Context, unit string) (child.Usage, error) {
	var u Usage
	err := c.do(ctx, http.MethodGet, PathUsage+"?unit="+url.QueryEscape(unit), nil, &u)
	return child.Usage{Memory: u.Memory, CPU: u.CPU}, err
}

// Logs opens the stream of the lines of a session's sidecars, before its first start, so no line is lost. r names
// the session, as for Start. The lines end when the session ends on the runner, the connection ends or ctx ends.
// Range over them to the end: that closes the stream. ended then reports whether the runner ended the stream: the
// session, with its sidecars, has ended there.
func (c *Client) Logs(ctx context.Context, r StartRequest) (lines iter.Seq[SidecarLine], ended func() bool, err error) {
	resp, err := c.call(ctx, http.MethodPost, PathLogs, r) //nolint:bodyclose // The iterator closes it.
	if err != nil {
		return nil, nil, err
	}
	whole := false
	return func(yield func(SidecarLine) bool) {
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, maxLogLine)
		for sc.Scan() {
			var l SidecarLine
			if json.Unmarshal(sc.Bytes(), &l) == nil && !yield(l) {
				return
			}
		}
		whole = sc.Err() == nil
	}, func() bool { return whole }, nil
}

// Start asks the runner to start a session's server, or a probe, and speaks to it as a child process. spec's
// OnMessage, OnBadLine, MaxMessage and WriteTimeout apply. ctx bounds the start only: the server lives on until it
// stops. When the stream breaks, the server waits on the runner: Reattach takes it again.
func (c *Client) Start(ctx context.Context, r StartRequest, spec child.Spec) (*Server, error) {
	p := newStdio(r)
	if err := p.open(ctx, c, PathStart); err != nil {
		p.close()
		return nil, fmt.Errorf("runner: start: %w", err)
	}
	return &Server{Process: child.Attach(p, p.in, p.outR, spec), io: p}, nil
}

// Server is a server on a remote runner, as the gateway speaks to it.
type Server struct {
	*child.Process
	io *stdio
}

// Reattach takes the server again on c, a new connection of its runner, after the old one broke. The calls that
// were in flight are lost: the gateway answered them with an error.
func (s *Server) Reattach(ctx context.Context, c *Client) error {
	if err := s.io.open(ctx, c, PathAttach); err != nil {
		return fmt.Errorf("runner: attach: %w", err)
	}
	return nil
}

// Lose ends the server's output: its runner is gone for good. The process is done then.
func (s *Server) Lose() { s.io.lose() }

// Ended reports whether the runner said that the server's unit has ended. A server that is done for another reason,
// such as a lost runner, may still run.
func (s *Server) Ended() bool {
	s.io.mu.Lock()
	defer s.io.mu.Unlock()
	return s.io.ended
}

// stdio is a server's standard input and output on the gateway. They outlive one stream.
type stdio struct {
	req StartRequest
	// in is what the child process writes. pump is its other end: inLoop passes each whole line on to the stream.
	in, pump net.Conn
	// outR is what the child process reads. Each stream writes its whole lines to outW.
	outR *io.PipeReader
	outW *io.PipeWriter

	mu sync.Mutex
	// c, unit, body and cancel are the stream's. body is nil while no stream carries the server.
	c      *Client
	unit   string
	body   *io.PipeWriter
	cancel context.CancelFunc
	// changed is closed when the stream changes.
	changed chan struct{}
	// ended is set when the runner said that the unit has ended.
	ended bool
	// inputClosed is set when the child process closed its input, and gone when the runner is gone for good.
	inputClosed, gone bool
}

func newStdio(r StartRequest) *stdio {
	in, pump := net.Pipe()
	outR, outW := io.Pipe()
	p := &stdio{req: r, in: in, pump: pump, outR: outR, outW: outW, changed: make(chan struct{})}
	go p.inLoop()
	return p
}

// open opens a stream at path and makes it the server's stream.
func (p *stdio) open(ctx context.Context, c *Client, path string) error {
	bodyR, bodyW := io.Pipe()
	resp, cancel, err := c.stream(ctx, path, HeaderStart, p.req, bodyR) //nolint:bodyclose // outLoop closes it.
	if err != nil {
		return err
	}
	p.mu.Lock()
	old := p.cancel
	p.c, p.unit, p.body, p.cancel = c, resp.Header.Get(HeaderUnit), bodyW, cancel
	if p.inputClosed {
		_ = bodyW.Close()
	}
	if !p.gone {
		close(p.changed)
		p.changed = make(chan struct{})
	}
	p.mu.Unlock()
	if old != nil {
		old()
	}
	go p.outLoop(resp.Body, bodyW)
	return nil
}

// inLoop passes each whole line that the child process writes to the stream. While no stream carries the server,
// the line waits. When the child process closes its input, the stream's body ends.
func (p *stdio) inLoop() {
	_ = eachLine(p.pump, func(line []byte) error {
		p.send(line)
		return nil
	})
	p.mu.Lock()
	p.inputClosed = true
	if p.body != nil {
		_ = p.body.Close()
	}
	p.mu.Unlock()
}

// send writes one line to the stream, once there is one. A stream that breaks in the write loses the line.
func (p *stdio) send(line []byte) {
	for {
		p.mu.Lock()
		body, changed, gone := p.body, p.changed, p.gone
		p.mu.Unlock()
		if gone {
			return
		}
		if body != nil {
			_, _ = body.Write(line)
			return
		}
		<-changed
	}
}

// outLoop passes each whole line of one stream to the child process. A line over maxLineBytes goes, as on the
// runner. When the stream ends, the server has ended: its output ends. When the stream breaks, the server waits on
// the runner for a new stream.
func (p *stdio) outLoop(body io.ReadCloser, mine *io.PipeWriter) {
	defer func() { _ = body.Close() }()
	var werr error
	err := eachLine(body, func(line []byte) error {
		_, werr = p.outW.Write(line)
		return werr
	})
	switch {
	case werr != nil:
	case err == nil:
		p.mu.Lock()
		p.ended = true
		p.mu.Unlock()
		_ = p.outW.Close()
	default:
		p.detach(mine)
	}
}

// detach forgets a stream that broke, unless a newer one has taken its place.
func (p *stdio) detach(body *io.PipeWriter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.body == body {
		p.body = nil
		p.cancel()
	}
}

// lose ends the output for good, and the stream with it.
func (p *stdio) lose() {
	p.mu.Lock()
	if !p.gone {
		p.gone = true
		close(p.changed)
	}
	p.mu.Unlock()
	_ = p.outW.CloseWithError(errors.New("the runner is gone"))
	p.close()
}

// close ends the stream and the input.
func (p *stdio) close() {
	p.mu.Lock()
	cancel := p.cancel
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	_ = p.pump.Close()
}

// stream gives the client and the unit of the current stream.
func (p *stdio) stream() (*Client, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.c, p.unit
}

func (p *stdio) CloseInput() error { return p.in.Close() }
func (p *stdio) Terminate()        { p.signal("TERM") }

// Kill sends SIGKILL to the unit, and ends the output: the runner stops the unit when no stream takes it again,
// even when the signal does not reach it.
func (p *stdio) Kill() {
	p.signal("KILL")
	p.lose()
}

// Wait ends the stream. The runner ends it first when the unit has exited.
func (p *stdio) Wait() error {
	p.close()
	return nil
}

func (p *stdio) signal(sig string) {
	c, unit := p.stream()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	_ = c.Signal(ctx, unit, sig)
}

// Usage reads the unit's memory and CPU on the runner's host.
func (p *stdio) Usage() (child.Usage, error) {
	c, unit := p.stream()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return c.Usage(ctx, unit)
}
