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
	"time"

	"github.com/Altirix/switchboard/internal/child"
)

// This file is the gateway's side: it takes a runner's connection and calls the runner's API over it.

// ErrRefused is the cause of a runner that the gateway did not let in.
var ErrRefused = errors.New("runner refused")

// Accept reads a runner's Hello on a new connection, which TLS already protects when the gateway has a certificate.
// check decides whether the runner may come in; its error goes back to the runner. On success the connection
// carries HTTP/2 to the runner, and the Client calls it.
func Accept(ctx context.Context, c net.Conn, check func(Hello) error) (*Client, Hello, error) {
	br := bufio.NewReader(c)
	_ = c.SetDeadline(time.Now().Add(greetTimeout))
	var h Hello
	if err := readJSONLine(br, &h); err != nil {
		_ = c.Close()
		return nil, Hello{}, fmt.Errorf("greeting: %w", err)
	}
	if err := check(h); err != nil {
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
	return &Client{cc: cc, done: done}, h, nil
}

// Client calls one runner's API over its connection.
type Client struct {
	cc   *http.ClientConn
	done <-chan struct{}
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

// refusal is the runner's answer to a request that it did not run.
func refusal(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("runner: %s", strings.TrimSpace(string(b)))
}

// Signal sends TERM or KILL to a unit that the runner started.
func (c *Client) Signal(ctx context.Context, unit, sig string) error {
	resp, err := c.call(ctx, http.MethodPost, PathSignal, SignalRequest{Unit: unit, Signal: sig})
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// End stops a session's sidecars. With remove, the runner also deletes the session's folders.
func (c *Client) End(ctx context.Context, session string, remove bool) error {
	resp, err := c.call(ctx, http.MethodPost, PathEnd, EndRequest{Session: session, Remove: remove})
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// Usage reads the memory and CPU of a unit that the runner started.
func (c *Client) Usage(ctx context.Context, unit string) (child.Usage, error) {
	resp, err := c.call(ctx, http.MethodGet, PathUsage+"?unit="+url.QueryEscape(unit), nil)
	if err != nil {
		return child.Usage{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var u Usage
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&u); err != nil {
		return child.Usage{}, fmt.Errorf("runner: usage: %w", err)
	}
	return child.Usage{Memory: u.Memory, CPU: u.CPU}, nil
}

// Logs opens the stream of the lines of a session's sidecars, before its first start, so no line is lost. r names
// the session, as for Start. The lines end when the session ends on the runner, the connection ends or ctx ends.
// Range over them to the end: that closes the stream.
func (c *Client) Logs(ctx context.Context, r StartRequest) (iter.Seq[SidecarLine], error) {
	resp, err := c.call(ctx, http.MethodPost, PathLogs, r) //nolint:bodyclose // The iterator closes it.
	if err != nil {
		return nil, err
	}
	return func(yield func(SidecarLine) bool) {
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 2*maxSidecarLine)
		for sc.Scan() {
			var l SidecarLine
			if json.Unmarshal(sc.Bytes(), &l) == nil && !yield(l) {
				return
			}
		}
	}, nil
}

// Start asks the runner to start a session's server, or a probe, and speaks to it as a child process. spec's
// OnMessage, OnBadLine, MaxMessage and WriteTimeout apply. ctx bounds the start only: the server lives on until it
// stops.
func (c *Client) Start(ctx context.Context, r StartRequest, spec child.Spec) (*child.Process, error) {
	hdr, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	// The server's input: the child writes in, with a write deadline, and the request's body reads it out.
	in, body := net.Pipe()
	stream, cancel := context.WithCancel(context.WithoutCancel(ctx))
	req, err := http.NewRequestWithContext(stream, http.MethodPost, "http://runner"+PathStart, body)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set(HeaderStart, string(hdr))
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
		_ = in.Close()
		return nil, fmt.Errorf("runner: start: %w", err)
	}
	p := &stdio{c: c, unit: resp.Header.Get(HeaderUnit), in: in, cancel: cancel}
	return child.Attach(p, in, resp.Body, spec), nil
}

// stdio is a server in a unit of a remote runner, as the gateway's child.Process sees it.
type stdio struct {
	c      *Client
	unit   string
	in     net.Conn
	cancel context.CancelFunc
}

func (p *stdio) CloseInput() error { return p.in.Close() }
func (p *stdio) Terminate()        { p.signal("TERM") }

// Kill sends SIGKILL to the unit, and ends the stream: the runner stops the unit when its stream ends, even when the
// signal does not reach it.
func (p *stdio) Kill() {
	p.signal("KILL")
	p.cancel()
}

// Wait ends the stream. The runner ends it first when the unit has exited.
func (p *stdio) Wait() error {
	p.cancel()
	return nil
}

func (p *stdio) signal(sig string) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	_ = p.c.Signal(ctx, p.unit, sig)
}

// Usage reads the unit's memory and CPU on the runner's host.
func (p *stdio) Usage() (child.Usage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return p.c.Usage(ctx, p.unit)
}
