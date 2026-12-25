package remote

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/sidecar"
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
	sock, err := sidecar.Dial(ctx, runner.SocketPath(s.sockets, req.Sidecar))
	cancel()
	if err != nil {
		a.refuse(w, http.StatusBadGateway, fmt.Errorf("sidecar %s of session %s: %w", req.Sidecar, req.Session, err))
		return
	}
	// The end of the stream closes the socket: a sidecar that keeps its side open must not hold the connection.
	defer context.AfterFunc(r.Context(), func() { _ = sock.Close() })()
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
	bodyR, bodyW := io.Pipe()
	resp, cancel, err := c.stream(ctx, PathView, HeaderView, ViewRequest{Session: session, Sidecar: sidecar}, bodyR) //nolint:bodyclose // The connection's Close closes it.
	if err != nil {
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
