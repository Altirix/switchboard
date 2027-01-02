package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

// This file ends sessions: the idle reaper, parked cleanup and shutdown.

func (s *Server) remove(id string) {
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
}

func (s *Server) all() []*Session {
	return locked(&s.mu, func() []*Session { return slices.Collect(maps.Values(s.sessions)) })
}

// Reap ends each session that has been idle longer than its project allows (docs/design.md, section 5.4). It
// returns when they have ended.
func (s *Server) Reap() {
	now := s.opt.Now()
	s.endAll("idle", func(sess *Session) bool { return sess.idleFor(now) > time.Duration(sess.project.kind.IdleTimeout) })
	s.deleteOldParked(now)
}

// deleteOldParked deletes each parked session past its DeleteAfter, with its work, and audits it.
func (s *Server) deleteOldParked(now time.Time) {
	old := locked(&s.mu, func() []SessionInfo {
		var out []SessionInfo
		for _, p := range s.parked {
			if !p.DeleteAfter.IsZero() && !now.Before(p.DeleteAfter) {
				out = append(out, p)
			}
		}
		return out
	})
	for _, p := range old {
		err := s.DiscardParked(p.Session)
		if errors.Is(err, ErrNoSession) {
			continue // The owner discarded it meanwhile.
		}
		entry := AuditEntry{
			Actor: "gateway", Project: p.Project, Session: p.Session, Action: "session.discard", Target: p.Branch(),
			Detail: fmt.Sprintf("parked longer than %s", s.cfg.parkedRetention()),
		}
		if err != nil {
			entry.Result, entry.Detail = "failed", entry.Detail+": "+err.Error()
		}
		s.Audit(entry)
	}
}

// RunReaper calls Reap at each tick until ctx ends.
func (s *Server) RunReaper(ctx context.Context, every time.Duration) { tick(ctx, every, s.Reap) }

// tick runs f at each interval of every, until ctx ends.
func tick(ctx context.Context, every time.Duration, f func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f()
		}
	}
}

// Shutdown ends every session and returns when they have ended, with the end paths that others started, such
// as the reaper. A session that still waits for its runner stays as it is, for the next start.
func (s *Server) Shutdown() {
	s.stop()
	s.endAll("shutdown", func(*Session) bool { return true })
	s.ending.Wait()
}

// endAll ends the sessions that keep accepts, at the same time, and returns when they have ended.
func (s *Server) endAll(reason string, keep func(*Session) bool) {
	var wg sync.WaitGroup
	for _, sess := range s.all() {
		if keep(sess) {
			wg.Go(func() { sess.end(reason) })
		}
	}
	wg.Wait()
}
