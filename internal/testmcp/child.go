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

// Display listens on the unix socket at path as an HTTP server, like websockify, until SIGTERM. A GET gets
// "display <path>?<query>", then the Cookie and X-Forwarded-User that it got, and a cookie and a policy of its own.
// A request to upgrade gets 101, then each byte back. It gives the exit code: 0 after SIGTERM, 4 when it cannot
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
		if r.Header.Get("Upgrade") != "" {
			c, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			_, _ = io.Copy(c, rw.Reader)
			_ = c.Close()
			return
		}
		w.Header().Set("Set-Cookie", "display=1")
		w.Header().Set("Content-Security-Policy", "default-src *")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		//nolint:gosec // G705: a fake for tests, in plain text.
		_, _ = fmt.Fprintf(w, "display %s?%s\ncookie=%s\nuser=%s\n", r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Cookie"), r.Header.Get("X-Forwarded-User"))
	})}
	go func() { _ = srv.Serve(l) }()
	<-term
	_ = srv.Close()
	return 0
}
