package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Altirix/switchboard/internal/child"
)

// This file is the end path of a session: stop the server, run the end steps, then park or remove the session.

// endTimeout bounds the capabilities' end steps, such as a WIP commit and push.
const endTimeout = 10 * time.Minute

// end runs the end path (docs/design.md, section 5.5): stop the server, run the capabilities' end steps, then
// delete the session's directory. When an end step fails, the session is parked and its directory stays.
func (s *Session) end(reason string) { s.endParked(reason, nil) }

// endLater marks the session as ending at once, and runs the rest of its end path in the background.
func (s *Session) endLater(reason string) {
	if proc, stream, ok := s.startEnd(reason); ok {
		go s.finishEnd(reason, proc, stream, nil)
	}
}

// endParked runs the end path, and parks the session even when every end step works: cause says why. A nil cause
// parks only when an end step fails.
func (s *Session) endParked(reason string, cause error) {
	if proc, stream, ok := s.startEnd(reason); ok {
		s.finishEnd(reason, proc, stream, cause)
	}
}

// startEnd marks the session as ending and takes its process. It reports false when the session already ends.
// Shutdown waits from here to the end of finishEnd, whichever goroutine runs it, such as the reaper's.
func (s *Session) startEnd(reason string) (*child.Process, chan []byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.leaving() {
		return nil, nil, false
	}
	s.state = StateEnding
	s.srv.ending.Add(1)
	proc, stream := s.proc, s.stream
	s.proc, s.stream, s.streamBytes = nil, nil, 0
	cause := fmt.Errorf("%w: %s", errEnding, reason)
	for _, cancel := range s.inflight {
		cancel(cause)
	}
	if s.binding != nil {
		s.binding(cause)
	}
	return proc, stream, true
}

// finishEnd stops the process and runs the rest of the end path. A park cause parks the session.
func (s *Session) finishEnd(reason string, proc *child.Process, stream chan []byte, park error) {
	defer s.srv.ending.Done()
	if stream != nil {
		close(stream)
	}
	if proc != nil {
		proc.Stop(s.grace())
	}
	// Wait for a bind that runs: it stops the process that it started, so no server outlives the session.
	s.bindLock.Lock()
	s.bindLock.Unlock() //nolint:staticcheck // SA2001: the lock is a wait for bind, not a guard.
	if !s.endOrphan(s.srv.base) {
		return
	}
	// The sidecars stop before the end steps, so the files that they write are complete in the WIP commit.
	s.stopSidecars()
	final := StateEnded
	if err := errors.Join(park, s.runEnders(reason)); err != nil {
		final = StateParked
		s.Log().Error("session parked: an end step failed; the directory stays", "reason", reason, "error", err.Error())
		s.srv.park(s, reason, err)
	} else if err := s.srv.removeSession(s.ProjectDir(), s.id); err != nil {
		s.Log().Error("cannot remove the session directory", "error", err.Error())
	}
	s.release()
	// The session leaves the list before it has its final state. So a reader of the list gets a parked session from the
	// parked ones, with the reason, and not from here.
	s.srv.remove(s.id)
	s.mu.Lock()
	s.state = final
	s.mu.Unlock()
	s.Emit(Event{Type: EventSessionEnd, Detail: string(final) + ": " + reason})
	entry := AuditEntry{Actor: s.actor(), User: s.edge.user, Project: s.project.Name, Session: s.id, Action: "session.end", Target: s.auditTarget(), Detail: reason}
	if final == StateParked {
		entry.Result = "parked"
	}
	s.srv.Audit(entry)
	s.srv.opt.Log.Info("session end", "session", s.id, "project", s.project.Name, "reason", reason, "state", string(final))
}

// release runs the Release hooks.
func (s *Session) release() {
	for _, r := range hooks[Releaser](s.project.kind.caps) {
		r.Release(s)
	}
}

// runEnders runs the end steps. They do not use the context of the request that ended the session: a client that
// goes away must not stop a WIP commit and push.
//
//nolint:contextcheck,nolintlint // contextcheck reads this to stop at the detached end path; nolintlint sees no issue here.
func (s *Session) runEnders(reason string) error {
	if !locked(&s.mu, func() bool { return s.prepared }) {
		return nil
	}
	ctx, cancel := context.WithTimeout(s.srv.base, endTimeout)
	defer cancel()
	var errs []error
	for name, e := range hooks[Ender](s.project.kind.caps) {
		if err := e.End(ctx, s, reason); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}
