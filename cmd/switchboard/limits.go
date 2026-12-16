package main

import (
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Limits of each listener: the MCP listener, the relay API and the portal (docs/gateway.md, section 14).
const (
	// headerTimeout cuts off a client that does not send its headers in time.
	headerTimeout = 10 * time.Second
	// idleTimeout closes a kept-alive connection that sends no new request. Without it, idle connections could
	// hold every place of maxConns.
	idleTimeout = 2 * time.Minute
	// bodyGrace and bodyMinRate bound the time to read a request body: bodyGrace, plus one second for each
	// bodyMinRate bytes read so far. A large upload at a fair rate passes. A client that sends a few bytes and then
	// stops is cut off, so it cannot hold a connection and the buffer of its body.
	bodyGrace   = 30 * time.Second
	bodyMinRate = 16 << 10
	// maxConns is the most open connections on each listener. More clients wait in the kernel's backlog.
	maxConns = 512
)

// serverLimits are the time limits of an HTTP server. Tests use short ones.
type serverLimits struct {
	header, idle, grace time.Duration
	minRate             int64
}

var defaultLimits = serverLimits{header: headerTimeout, idle: idleTimeout, grace: bodyGrace, minRate: bodyMinRate}

// httpServer serves h with the default limits.
func httpServer(h http.Handler) *http.Server { return defaultLimits.server(h) }

// server serves h with the limits. It sets no ReadTimeout and no WriteTimeout: a GET stream and a long call stay
// open for as long as they need. Only the read of a request body has a deadline, and it ends at the body's end.
func (lim serverLimits) server(h http.Handler) *http.Server {
	return &http.Server{Handler: lim.bodyDeadline(h), ReadHeaderTimeout: lim.header, IdleTimeout: lim.idle}
}

// bodyDeadline sets a read deadline on the connection while the handler reads the request body.
func (lim serverLimits) bodyDeadline(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server gives every request a body. A request with none has http.NoBody.
		if r.Body != http.NoBody {
			r.Body = &deadlineBody{ReadCloser: r.Body, rc: http.NewResponseController(w), lim: lim, start: time.Now()}
		}
		h.ServeHTTP(w, r)
	})
}

// deadline is when the read of a body that has n bytes so far must end.
func (lim serverLimits) deadline(start time.Time, n int64) time.Time {
	rate := time.Duration(lim.minRate)
	return start.Add(lim.grace + time.Duration(n/lim.minRate)*time.Second + time.Duration(n%lim.minRate)*time.Second/rate)
}

// deadlineBody moves the connection's read deadline before each read of the body.
type deadlineBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	lim   serverLimits
	start time.Time
	n     int64
	eof   bool
}

// Read reads the body under the deadline. At the body's end, the server clears the deadline and reads the
// connection in the background to see a client that goes away. After that, Read must not set a deadline again: the
// background read would fail at it and cancel the request's context, and so end a response that streams.
func (b *deadlineBody) Read(p []byte) (int, error) {
	if b.eof {
		return b.ReadCloser.Read(p)
	}
	_ = b.rc.SetReadDeadline(b.lim.deadline(b.start, b.n))
	n, err := b.ReadCloser.Read(p)
	b.n += int64(n)
	b.eof = err == io.EOF
	return n, err
}

// limitListen lets at most n connections of l be open at a time. Accept waits for a free place.
func limitListen(l net.Listener, n int) net.Listener {
	return &limitListener{Listener: l, sem: make(chan struct{}, n), done: make(chan struct{})}
}

type limitListener struct {
	net.Listener
	sem   chan struct{}
	done  chan struct{}
	close sync.Once
}

// Accept takes a place, then a connection. Closing the connection frees the place.
func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.sem <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &limitConn{Conn: c, release: sync.OnceFunc(func() { <-l.sem })}, nil
}

// Close closes the listener and ends an Accept that waits for a place.
func (l *limitListener) Close() error {
	err := l.Listener.Close()
	l.close.Do(func() { close(l.done) })
	return err
}

type limitConn struct {
	net.Conn
	release func()
}

// Close closes the connection and frees its place once.
func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}
