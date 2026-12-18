package remote

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// This file is the connection: the greeting, then HTTP/2 with the roles turned round. The runner dialled, so it is
// the TLS client. Then it serves HTTP/2, and the gateway is the HTTP/2 client.

// greetTimeout bounds the greeting on a new connection.
const greetTimeout = 10 * time.Second

// pingTimeout is how long a side waits for traffic before it sends a ping, and then for the ping's answer. A
// connection that does not answer is lost.
const pingTimeout = 15 * time.Second

// maxStreams bounds the streams of one connection: the sessions, the views and the calls in flight.
const maxStreams = 1000

// h2Config is the HTTP/2 config of both sides.
func h2Config() *http.HTTP2Config {
	return &http.HTTP2Config{MaxConcurrentStreams: maxStreams, SendPingTimeout: pingTimeout, PingTimeout: pingTimeout}
}

// protocols is HTTP/2 without TLS of its own: TLS, when there is TLS, is under the connection already.
func protocols() *http.Protocols {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &p
}

// link is the connection under HTTP/2. It hides the TLS type, so net/http speaks HTTP/2 at once and does not try
// TLS again, and it closes done when it closes.
type link struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func newLink(c net.Conn) *link { return &link{Conn: c, done: make(chan struct{})} }

func (l *link) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Conn.Close()
}

// oneListener gives one connection, then waits until that connection closes or the listener closes.
type oneListener struct {
	l      *link
	once   sync.Once
	closed chan struct{}
	stop   sync.Once
}

func newOneListener(l *link) *oneListener { return &oneListener{l: l, closed: make(chan struct{})} }

func (o *oneListener) Accept() (net.Conn, error) {
	var c net.Conn
	o.once.Do(func() { c = o.l })
	if c != nil {
		return c, nil
	}
	select {
	case <-o.l.done:
	case <-o.closed:
	}
	return nil, net.ErrClosed
}

// Close stops Accept. It leaves the connection to the server: a graceful shutdown lets its streams end first.
func (o *oneListener) Close() error {
	o.stop.Do(func() { close(o.closed) })
	return nil
}

func (o *oneListener) Addr() net.Addr { return o.l.LocalAddr() }

// shutdownGrace is how long a side that stops waits for its streams to end before it closes the connection.
const shutdownGrace = 2 * time.Second

// serveLink serves h on the connection until it closes or ctx ends.
func serveLink(ctx context.Context, c net.Conn, h http.Handler) error {
	l := newLink(c)
	srv := &http.Server{Handler: h, Protocols: protocols(), HTTP2: h2Config(), ReadHeaderTimeout: greetTimeout}
	shutDown := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(shutDown)
		// The streams that end now, such as those of the servers that the runner stopped, send their end first. ctx
		// has ended: the wait has its own time.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
		defer cancel()
		_ = srv.Shutdown(sctx)
		_ = srv.Close()
	})
	err := srv.Serve(newOneListener(l))
	if !stop() {
		// Serve returns as soon as the shutdown starts. The connection closes only when the shutdown is done, or the
		// ends of the last streams are lost.
		<-shutDown
	}
	_ = l.Close()
	if errors.Is(err, net.ErrClosed) || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// clientLink makes the HTTP/2 client of a connection. done is closed when the connection closes.
func clientLink(ctx context.Context, c net.Conn) (*http.ClientConn, <-chan struct{}, error) {
	l := newLink(c)
	used := false
	t := &http.Transport{
		Protocols: protocols(),
		HTTP2:     h2Config(),
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used {
				return nil, errors.New("the runner's connection is in use")
			}
			used = true
			return l, nil
		},
	}
	cc, err := t.NewClientConn(ctx, "http", "runner:80")
	if err != nil {
		_ = l.Close()
		return nil, nil, fmt.Errorf("runner connection: %w", err)
	}
	return cc, l.done, nil
}

// bufConn reads through the reader of the greeting, so bytes that it read past the greeting are not lost.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// writeJSONLine writes v as one line of JSON.
func writeJSONLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// readJSONLine reads one line of JSON into v. It reads no more than the line, so what follows stays in r.
func readJSONLine(r *bufio.Reader, v any) error {
	var line []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return err
		}
		line = append(line, chunk...)
		if len(line) > maxLine {
			return errors.New("the greeting is too long")
		}
		if !isPrefix {
			return json.Unmarshal(line, v)
		}
	}
}

// TLSOptions are how the runner checks the gateway's certificate: a pin, a CA file, or neither with Insecure.
type TLSOptions struct {
	// ServerName is the gateway's host name, for the CA check.
	ServerName string
	// CertSHA256 pins the gateway's certificate: the SHA-256 of its DER bytes, in hex.
	CertSHA256 string
	// CAFile holds the CA certificates that sign the gateway's certificate, in PEM.
	CAFile string
	// Insecure speaks plain TCP, for tests only.
	Insecure bool
}

// clientTLS gives the runner's TLS config, or nil with Insecure.
func (o TLSOptions) clientTLS() (*tls.Config, error) {
	switch {
	case o.Insecure:
		return nil, nil //nolint:nilnil // No TLS is a valid answer: the connection is plain TCP.
	case o.CertSHA256 != "":
		pin, err := hex.DecodeString(o.CertSHA256)
		if err != nil || len(pin) != sha256.Size {
			return nil, errors.New("certSha256 must be 64 hex digits")
		}
		return &tls.Config{
			MinVersion: tls.VersionTLS13,
			// The pin is the whole check: no CA and no name are needed.
			InsecureSkipVerify: true, //nolint:gosec // G402: VerifyPeerCertificate checks the pin in place of a CA.
			// VerifyConnection runs on a resumed session too.
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("the gateway sent no certificate")
				}
				got := sha256.Sum256(cs.PeerCertificates[0].Raw)
				if subtle.ConstantTimeCompare(got[:], pin) != 1 {
					return errors.New("the gateway's certificate does not match certSha256")
				}
				return nil
			},
		}, nil
	}
	pem, err := os.ReadFile(o.CAFile)
	if err != nil {
		return nil, fmt.Errorf("caFile: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("caFile holds no PEM certificate")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: o.ServerName}, nil
}

// SameToken reports whether got is want, in time that does not depend on where they differ, or on got's length.
func SameToken(got string, want []byte) bool {
	g, w := sha256.Sum256([]byte(got)), sha256.Sum256(want)
	return subtle.ConstantTimeCompare(g[:], w[:]) == 1
}

// ReadToken reads a token file: the token, without white space round it, of at least MinToken characters. Its error
// never holds the token.
func ReadToken(path string) ([]byte, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is the owner's config.
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	t := []byte(strings.TrimSpace(string(b)))
	if len(t) < MinToken {
		return nil, fmt.Errorf("token %s: use at least %d characters", path, MinToken)
	}
	return t, nil
}
