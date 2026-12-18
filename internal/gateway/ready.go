package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
)

// This file is the readiness probe (docs/gateway.md, section 12.3). It tests what a new session needs, so that an
// edge stops sending sessions before one fails to start. It tells only the name and the state of each check.

// The names of the readiness checks.
const (
	CheckState  = "state"
	CheckSpace  = "space"
	CheckRunner = "runner"
	CheckRelay  = "relay"
	CheckDrain  = "drain"
	// CheckRunners is the check of the remote runners.
	CheckRunners = "runners"
)

const (
	// readyCache is how long the results of the slow checks stay, so that many probes do not load the host.
	readyCache = 3 * time.Second
	// DefaultReadyTimeout limits one run of the slow checks.
	DefaultReadyTimeout = 2 * time.Second
	// RelayStale is how long the relay may stay away before the relay check fails. The relay long-polls the events
	// for 25 seconds at a time, so a live relay calls far more often.
	RelayStale = 2 * time.Minute
)

// ReadyPath is the path of the readiness probe on the MCP listener.
const ReadyPath = "/readyz"

// Check is the result of one readiness check. Reason is a fixed text that names no path and no secret. It is
// empty when the check passes.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

// Readiness is the result of the readiness probe. Ready is true when every check in Checks passes. Warnings are
// checks that do not decide Ready: a new session still starts when one fails, as with the relay.
type Readiness struct {
	Ready    bool    `json:"ready"`
	Checks   []Check `json:"checks"`
	Warnings []Check `json:"warnings,omitempty"`
}

// Failed gives the names of the checks that failed.
func (r Readiness) Failed() []string { return failed(r.Checks) }

// Warned gives the names of the warnings that failed.
func (r Readiness) Warned() []string { return failed(r.Warnings) }

func failed(checks []Check) []string {
	var out []string
	for _, c := range checks {
		if !c.OK {
			out = append(out, c.Name)
		}
	}
	return out
}

// Brief gives the result without the reasons.
func (r Readiness) Brief() Readiness {
	return Readiness{Ready: r.Ready, Checks: withoutReasons(r.Checks), Warnings: withoutReasons(r.Warnings)}
}

func withoutReasons(checks []Check) []Check {
	out := slices.Clone(checks)
	for i := range out {
		out[i].Reason = ""
	}
	return out
}

// slowCheck is a check that reads the disk or a socket. busy is true while a run of it has not returned, so that a
// hung disk holds at most one goroutine of each check.
type slowCheck struct {
	name string
	// run gives the public reason and the error of a failure, or two empty values.
	run  func(ctx context.Context) (string, error)
	busy atomic.Bool
}

// readyBook keeps the results of the slow checks. One run goes at a time: the probes during a run wait for it.
type readyBook struct {
	checks []*slowCheck
	mu     sync.Mutex
	last   []Check
	at     time.Time
	// running is closed when the run in flight ends. It is nil when no run is in flight.
	running chan struct{}
}

// newReadyBook makes the slow checks that the config needs.
func (s *Server) newReadyBook() *readyBook {
	b := &readyBook{checks: []*slowCheck{
		{name: CheckState, run: s.checkState},
		{name: CheckSpace, run: s.checkSpace},
	}}
	if s.cfg.Runner != nil {
		b.checks = append(b.checks, &slowCheck{name: CheckRunner, run: s.checkRunner})
	}
	return b
}

// Ready runs the readiness checks. The slow checks come from the last run when it is newer than a few seconds. The
// relay and drain checks are read each time, so a drain shows at once. The relay is a warning: without it, a new
// session still starts, and its work waits in the end path. The runners check is read each time too: it reads only
// the gateway's memory.
func (s *Server) Ready() Readiness {
	checks := s.ready.results(s)
	var warnings []Check
	if s.usesRelay() {
		warnings = append(warnings, s.checkRelay())
	}
	d := Check{Name: CheckDrain, OK: !locked(&s.mu, func() bool { return s.draining })}
	if !d.OK {
		d.Reason = "the host drains"
	}
	checks = append(checks, d)
	if s.runners != nil {
		checks = append(checks, s.runners.readiness())
	}
	return Readiness{Ready: len(failed(checks)) == 0, Checks: checks, Warnings: warnings}
}

// results gives the results of the slow checks, from the cache or from a new run.
func (b *readyBook) results(s *Server) []Check {
	b.mu.Lock()
	for {
		if b.last != nil && s.opt.Now().Sub(b.at) < readyCache {
			out := slices.Clone(b.last)
			b.mu.Unlock()
			return out
		}
		if b.running == nil {
			break
		}
		running := b.running
		b.mu.Unlock()
		<-running
		b.mu.Lock()
	}
	b.running = make(chan struct{})
	b.mu.Unlock()
	out, errs := b.run(s)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.logChanges(s, out, errs)
	b.last, b.at = out, s.opt.Now()
	close(b.running)
	b.running = nil
	return slices.Clone(out)
}

type checkResult struct {
	i      int
	reason string
	err    error
}

// run runs the slow checks at the same time. A check that does not return in time fails, and so does a check
// whose earlier run has not returned yet. errs holds the error of each failed check, for the log. A run serves each
// probe that waits for it, so it does not use the context of a request.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached run; nolintlint sees no issue here.
func (b *readyBook) run(s *Server) (out []Check, errs []error) {
	ctx, cancel := context.WithTimeout(s.base, s.opt.ReadyTimeout)
	defer cancel()
	out, errs = make([]Check, len(b.checks)), make([]error, len(b.checks))
	done := make(chan checkResult, len(b.checks))
	pending := 0
	for i, c := range b.checks {
		out[i], errs[i] = Check{Name: c.name, Reason: "no answer in time"}, errNoAnswer
		if !c.busy.CompareAndSwap(false, true) {
			continue
		}
		pending++
		go func() {
			reason, err := c.run(ctx)
			// The check is free again before its result is sent, so a probe right after this run can start it.
			c.busy.Store(false)
			done <- checkResult{i: i, reason: reason, err: err}
		}()
	}
	for ; pending > 0; pending-- {
		select {
		case r := <-done:
			out[r.i].OK, out[r.i].Reason, errs[r.i] = r.reason == "", r.reason, r.err
		case <-ctx.Done():
			return out, errs
		}
	}
	return out, errs
}

var errNoAnswer = errors.New("no answer in time")

// logChanges logs each slow check whose state changed since the last run, so that a failing check does not fill
// the log at each probe.
func (b *readyBook) logChanges(s *Server, out []Check, errs []error) {
	for i, c := range out {
		was := b.last == nil || b.last[i].OK
		switch {
		case was && !c.OK:
			s.opt.Log.Warn("not ready", "check", c.Name, "error", errs[i].Error())
		case !was && c.OK:
			s.opt.Log.Info("ready again", "check", c.Name)
		}
	}
}

// checkState writes and removes a file in the state folder, as a new session does.
func (s *Server) checkState(context.Context) (string, error) {
	f, err := os.CreateTemp(s.cfg.StateDir, ".ready-*")
	if err != nil {
		return "the state folder is not writable", err
	}
	_, werr := f.WriteString("ready\n")
	if err := errors.Join(werr, f.Close(), os.Remove(f.Name())); err != nil {
		return "the state folder is not writable", err
	}
	return "", nil
}

// checkSpace compares the free space of the state folder with minFreeSpace.
func (s *Server) checkSpace(context.Context) (string, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.cfg.StateDir, &st); err != nil {
		return "cannot read the free space of the state folder", err
	}
	free := st.Bavail * uint64(st.Bsize) //nolint:gosec // G115: a block size is never below zero.
	if free < uint64(s.cfg.MinFreeSpace) {
		return "the state folder has less free space than minFreeSpace", fmt.Errorf("%d bytes free, below %d", free, s.cfg.MinFreeSpace)
	}
	return "", nil
}

// checkRunner asks the runner to answer.
func (s *Server) checkRunner(ctx context.Context) (string, error) {
	if err := runner.Ping(ctx, s.cfg.Runner.Socket); err != nil {
		return "the runner does not answer", err
	}
	return "", nil
}

// usesRelay reports whether a kind uses the relay capability.
func (s *Server) usesRelay() bool {
	for _, k := range s.kinds {
		if k.Has("relay") {
			return true
		}
	}
	return false
}

// relayCall notes a call of the relay, at its start and at its end. Call the function that it gives when the call
// ends.
func (s *Server) relayCall() (end func()) {
	note := func() { s.relaySeen.Store(s.opt.Now().UnixNano()) }
	note()
	return note
}

// checkRelay passes when the relay's last call started or ended less than RelayStale ago.
func (s *Server) checkRelay() Check {
	c := Check{Name: CheckRelay, OK: true}
	seen := s.relaySeen.Load()
	switch {
	case seen == 0:
		c.OK, c.Reason = false, "the relay has not called since the start"
	case s.opt.Now().Sub(time.Unix(0, seen)) > RelayStale:
		c.OK, c.Reason = false, "the relay has not called for "+RelayStale.String()
	}
	return c
}

// serveReady answers the readiness probe: 200 when every check passes, else 503. The body names each check and its
// state. With ?verbose, it also gives the reason of each failed check.
func (s *Server) serveReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rd := s.Ready()
	if !r.URL.Query().Has("verbose") {
		rd = rd.Brief()
	}
	status := http.StatusOK
	if !rd.Ready {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, rd)
}
