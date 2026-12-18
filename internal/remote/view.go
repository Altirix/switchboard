package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// This file carries a connection to a sidecar's socket over one stream, such as the WebSocket of a display. The
// gateway's portal checks the browser first: the runner only joins the stream to the socket.

// viewDialTimeout bounds the dial of a sidecar's socket.
const viewDialTimeout = 10 * time.Second

// view joins the stream to the socket of a sidecar of a session that runs on this runner.
func (a *Agent) view(w http.ResponseWriter, r *http.Request) {
	req, err := ParseView([]byte(r.Header.Get(HeaderView)))
	if err != nil {
		a.refuse(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	s := a.sessions[req.Session]
	a.mu.Unlock()
	if s == nil {
		a.refuse(w, http.StatusNotFound, fmt.Errorf("session %s does not run on this runner", req.Session))
		return
	}
	if _, ok := s.k.Sidecars[req.Sidecar]; !ok {
		a.refuse(w, http.StatusNotFound, fmt.Errorf("the kind of session %s has no sidecar %s", req.Session, req.Sidecar))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), viewDialTimeout)
	var d net.Dialer
	sock, err := d.DialContext(ctx, "unix", socketPath(s.sockets, req.Sidecar))
	cancel()
	if err != nil {
		a.refuse(w, http.StatusBadGateway, fmt.Errorf("sidecar %s of session %s: %w", req.Sidecar, req.Session, err))
		return
	}
	defer func() { _ = sock.Close() }()
	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	if rc.Flush() != nil {
		return
	}
	go func() {
		_, _ = io.Copy(sock, r.Body)
		if uc, ok := sock.(*net.UnixConn); ok {
			_ = uc.CloseWrite() // The gateway closed its side: the sidecar reads the end.
		}
	}()
	_, _ = io.Copy(flusher{w: w, rc: rc}, sock)
}

// flusher sends each write on at once: a display does not wait for a full buffer.
type flusher struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flusher) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}

// View opens a connection to the socket of a sidecar of a session on the runner. The connection lives until Close,
// or until the runner's connection ends: ctx bounds only the open.
func (c *Client) View(ctx context.Context, session, sidecar string) (net.Conn, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, fmt.Errorf("runner: view: %w", err)
	}
	hdr, err := json.Marshal(ViewRequest{Session: session, Sidecar: sidecar})
	if err != nil {
		return nil, err
	}
	bodyR, bodyW := io.Pipe()
	stream, cancel := context.WithCancel(context.WithoutCancel(ctx))
	req, err := http.NewRequestWithContext(stream, http.MethodPost, "http://runner"+PathView, bodyR)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set(HeaderView, string(hdr))
	// A cancel of ctx in the open ends the stream. After the open, the stream is the connection's.
	stop := context.AfterFunc(ctx, cancel)
	resp, err := c.cc.RoundTrip(req)
	stop()
	if err == nil && resp.StatusCode != http.StatusOK {
		err = refusal(resp)
	}
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		cancel()
		_ = bodyW.Close()
		return nil, fmt.Errorf("runner: view: %w", err)
	}
	return &streamConn{r: resp.Body, w: bodyW, cancel: cancel, local: c.local, remote: c.remote}, nil
}

// streamConn is one stream as a connection.
type streamConn struct {
	r             io.ReadCloser
	w             *io.PipeWriter
	cancel        context.CancelFunc
	local, remote net.Addr
	once          sync.Once
}

func (s *streamConn) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *streamConn) Write(p []byte) (int, error) { return s.w.Write(p) }

func (s *streamConn) Close() error {
	s.once.Do(func() {
		_ = s.w.Close()
		_ = s.r.Close()
		s.cancel()
	})
	return nil
}

func (s *streamConn) LocalAddr() net.Addr  { return s.local }
func (s *streamConn) RemoteAddr() net.Addr { return s.remote }

// The deadlines are not kept: a stream ends with Close, or with its runner's connection.
func (s *streamConn) SetDeadline(time.Time) error      { return nil }
func (s *streamConn) SetReadDeadline(time.Time) error  { return nil }
func (s *streamConn) SetWriteDeadline(time.Time) error { return nil }
