package testmcp

// This file holds only code that runs in the child process, which reports no coverage to the test that started it.
// ci/coverage.json lists it in childOnlyFiles, so the changed-line check leaves it out.

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// exit ends a child process without the race detector's end of run, which sleeps a second at each exit
// (GORACE atexit_sleep_ms). A gateway starts a child for each kind at its probe, so the sleep made each test that
// makes a gateway seconds slower. The fake's own tests run it in the test process, with the race detector.
func exit(code int) { syscall.Exit(code) }

// MainIfChild runs the fake server and exits when EnvVar is set. Call it first in TestMain.
//
// A test binary that a test binary started, without EnvVar, exits at once. Without this guard, a bug or a mutant
// that drops the child's environment makes each child run every test again: a fork bomb.
func MainIfChild() {
	mode := os.Getenv(EnvVar)
	if mode == "" {
		if startedBySelf() {
			_, _ = fmt.Fprintln(os.Stderr, "testmcp: a test binary started itself without "+EnvVar+": stopping, to prevent recursion")
			exit(97)
		}
		return
	}
	if mode == ModeSidecar {
		exit(Sidecar(os.Getenv(SocketVar)))
	}
	if mode == ModeDisplay {
		exit(Display(os.Getenv(SocketVar)))
	}
	if mode == ModeNoise {
		_, _ = fmt.Fprintln(os.Stdout, "starting up, not JSON")
	}
	term := make(chan os.Signal, 1)
	if mode == ModeStubborn {
		signal.Notify(term, syscall.SIGTERM)
	}
	s := &Server{
		Out: os.Stdout, Getwd: os.Getwd, Environ: os.Environ, Exit: exit,
		Huge: mode == ModeHuge, Paged: mode == ModePaged, BadInit: mode == ModeBadInit,
		PingInit: mode == ModePingInit,
		HangInit: mode == ModeHangInit && os.Getenv("SWITCHBOARD_PROBE") == "",
	}
	if mode == ModeDeaf {
		s.Deaf = func() {
			signal.Notify(term, syscall.SIGTERM)
			<-term
			exit(0)
		}
	}
	s.Serve(os.Stdin)
	if mode == ModeStubborn {
		// Wait for ever: only SIGKILL ends a stubborn server.
		for range term {
		}
	}
	exit(0)
}

// Display listens on the unix socket at path as an HTTP server, like websockify, until SIGTERM. A plain request
// gets a page with a script, which the portal must never show. A request to upgrade with the query "refuse" gets
// 403 and a body. Any other request to upgrade gets 101 with a cookie, then a line with the Cookie and
// X-Forwarded-User that it got, then each byte back. It gives the exit code: 0 after SIGTERM, 4 when it cannot
// listen.
func Display(path string) int {
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "display:", err)
		return 4
	}
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Upgrade") == "":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<script>alert('sidecar page')</script>")
		case r.URL.Query().Has("refuse"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<script>alert('sidecar refusal')</script>")
		default:
			c, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSet-Cookie: display=1\r\n\r\n"+
				"cookie=%s user=%s\n", r.Header.Get("Cookie"), r.Header.Get("X-Forwarded-User"))
			_ = rw.Flush()
			_, _ = io.Copy(c, rw.Reader)
			_ = c.Close()
		}
	})}
	go func() { _ = srv.Serve(l) }()
	<-term
	_ = srv.Close()
	return 0
}
