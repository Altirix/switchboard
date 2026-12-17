package testmcp

// This file holds only code that runs in the child process, which reports no coverage to the test that started it.
// ci/coverage.json lists it in childOnlyFiles, so the changed-line check leaves it out.

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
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
