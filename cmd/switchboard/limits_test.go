package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serveLimited serves h with lim on a new local listener and gives its address.
func serveLimited(t *testing.T, lim serverLimits, h http.Handler) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := lim.server(h)
	go func() { _ = hs.Serve(limitListen(ln, maxConns)) }()
	t.Cleanup(func() { _ = hs.Close() })
	return ln.Addr().String()
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// A client that sends its headers and a part of its body, then stops, is cut off. Before the body deadline it held
// the connection and the handler's buffer for as long as it liked.
func TestSlowBodyIsCutOff(t *testing.T) {
	t.Parallel()
	got := make(chan error, 1)
	addr := serveLimited(t, serverLimits{header: wait, idle: wait, grace: 50 * time.Millisecond, minRate: 1 << 20},
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			got <- err
		}))
	c := dial(t, addr)
	_, _ = fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\na")
	select {
	case err := <-got:
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Errorf("read of a stalled body: %v, want a timeout", err)
		}
	case <-time.After(wait):
		t.Fatal("the server still reads a stalled body")
	}
}

// Once the body is read, the deadline is gone: a response that streams for longer keeps its context.
func TestStreamOutlivesTheBodyDeadline(t *testing.T) {
	t.Parallel()
	grace := 50 * time.Millisecond
	addr := serveLimited(t, serverLimits{header: wait, idle: wait, grace: grace, minRate: 1 << 20},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// A decoder can read again after the end. That read must not bring the deadline back.
			if _, err := r.Body.Read(make([]byte, 1)); err != io.EOF {
				http.Error(w, fmt.Sprint(err), http.StatusBadRequest)
				return
			}
			timer := time.NewTimer(10 * grace)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				_, _ = io.WriteString(w, "cancelled")
			case <-timer.C:
				_, _ = io.WriteString(w, "kept")
			}
		}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "kept" {
		t.Errorf("the stream after the body: %q", b)
	}
}

// The limits that the binary uses. A change here is a change of behaviour, so the docs must change too.
func TestDefaultLimits(t *testing.T) {
	t.Parallel()
	want := serverLimits{header: 10 * time.Second, idle: 2 * time.Minute, grace: 30 * time.Second, minRate: 16 << 10}
	if defaultLimits != want || maxConns != 512 {
		t.Errorf("limits %+v and %d connections, want %+v and 512", defaultLimits, maxConns, want)
	}
}

// A body that comes at a fair rate is read to its end, after the grace time: each byte read moves the deadline on.
func TestFairBodyOutlivesTheGrace(t *testing.T) {
	t.Parallel()
	const size = 6
	got := make(chan error, 1)
	// Each byte adds 100ms to the 50ms of grace. The first byte comes at once, then one each 60ms: 300ms in all.
	addr := serveLimited(t, serverLimits{header: wait, idle: wait, grace: 50 * time.Millisecond, minRate: 10},
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err == nil && len(b) != size {
				err = fmt.Errorf("read %d bytes", len(b))
			}
			got <- err
		}))
	c := dial(t, addr)
	_, _ = fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
	for i := range size {
		if i > 0 {
			<-time.After(60 * time.Millisecond)
		}
		_, _ = io.WriteString(c, "a")
	}
	select {
	case err := <-got:
		if err != nil {
			t.Errorf("read of a fair body: %v", err)
		}
	case <-time.After(wait):
		t.Fatal("the server did not finish the body")
	}
}

func TestBodyDeadlineGrowsWithTheBody(t *testing.T) {
	t.Parallel()
	lim := serverLimits{grace: 30 * time.Second, minRate: 16 << 10}
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for n, want := range map[int64]time.Duration{
		0:        30 * time.Second,
		16 << 10: 31 * time.Second,
		8 << 10:  30*time.Second + 500*time.Millisecond,
		1 << 30:  30*time.Second + 65536*time.Second,
	} {
		if got := lim.deadline(start, n).Sub(start); got != want {
			t.Errorf("deadline after %d bytes = %s, want %s", n, got, want)
		}
	}
}

// A request without a body gets no deadline, and a kept-alive connection serves the next request.
func TestNoBodyNoDeadline(t *testing.T) {
	t.Parallel()
	addr := serveLimited(t, serverLimits{header: wait, idle: wait, grace: time.Nanosecond, minRate: 1},
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	c := dial(t, addr)
	r := bufio.NewReader(c)
	for range 2 {
		_, _ = fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(b) != "ok" {
			t.Fatalf("body %q", b)
		}
	}
}

func TestLimitListener(t *testing.T) {
	t.Parallel()
	inner, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := limitListen(inner, 1).(*limitListener)
	dial(t, inner.Addr().String())
	dial(t, inner.Addr().String())
	first, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case l.sem <- struct{}{}:
		t.Fatal("a place is free while the only one is in use")
	default:
	}
	// A second Close must not free a second place.
	_ = first.Close()
	_ = first.Close()
	if len(l.sem) != 0 {
		t.Fatalf("places in use after close: %d", len(l.sem))
	}
	second, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	// An Accept that waits for a place ends when the listener closes.
	waiting := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		waiting <- err
	}()
	_ = l.Close()
	if err := <-waiting; err == nil {
		t.Error("Accept after Close must fail")
	}
	_ = second.Close()
	if _, err := l.Accept(); err == nil {
		t.Error("Accept on a closed listener must fail")
	}
}
