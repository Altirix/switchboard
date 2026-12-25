package gateway

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/Altirix/switchboard/internal/remote"
)

// This file ends the units of a session on the runner of the gateway's host, before the end steps read its files. A
// kill of the gateway or of the runner leaves the units running, and they can still write.

// unitsLeft is what the gateway knows of the units of a session on its runner. Only the runner's word counts: a
// connection that broke says nothing about them.
type unitsLeft struct {
	// server is the session's last server.
	server atomic.Pointer[remote.Server]
	// sidecars is set from a start of the sidecars until the runner said that the session ended.
	sidecars atomic.Bool
	// unsure is set when a unit may run that no stream tells of: after a crash of the gateway, or during a start.
	unsure atomic.Bool
}

// unitsMayRun reports whether a unit of the session may still run on the runner of the gateway's host.
func (s *Session) unitsMayRun() bool {
	srv := s.units.server.Load()
	return s.LocksEnforced() && (s.units.unsure.Load() || s.units.sidecars.Load() || srv != nil && !srv.Ended())
}

// unitsEnded keeps that the runner has ended each unit of the session.
func (s *Session) unitsEnded() {
	s.units.server.Store(nil)
	s.units.sidecars.Store(false)
	s.units.unsure.Store(false)
}

// endLost ends what is left of a session on c, its runner that is back without the session's server.
func (s *Session) endLost(ctx context.Context, c *remote.Client) {
	ctx, cancel := context.WithTimeout(ctx, endTimeout)
	defer cancel()
	if err := c.End(ctx, remote.EndRequest{Session: s.id, Remove: true}); err != nil {
		s.Log().Warn("the runner did not end the session's units", "error", err.Error())
		return
	}
	s.unitsEnded()
}

// endRetry is the wait before the gateway asks the runner again to end a session's units.
const endRetry = 2 * time.Second

// endUnits stops the units of a session that ends, and its sidecars. When a unit may still run on the runner of the
// gateway's host, it waits for that runner. It reports false when the gateway stops first: the session then stays as
// it is, and the next start finds it as an orphan. When the runner does not come back in time, Paused does not read
// the session's files, and the session parks.
func (s *Session) endUnits(ctx context.Context) bool {
	if !s.unitsMayRun() {
		s.stopSidecars()
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, endTimeout)
	defer cancel()
	wait, stopWait := context.WithCancel(ctx)
	defer stopWait()
	go func() {
		select {
		case <-s.srv.stopping:
			stopWait()
		case <-wait.Done():
		}
	}()
	for {
		c, err := s.srv.runners.await(wait, LocalRunner)
		if err != nil {
			break
		}
		if err = c.End(ctx, s.endRequest(true)); err == nil {
			s.unitsEnded()
			return true
		}
		s.Log().Warn("the runner did not end the session's units; trying again", "error", err.Error())
		select {
		case <-time.After(endRetry):
		case <-wait.Done():
		}
		if wait.Err() != nil {
			break
		}
	}
	if ctx.Err() == nil {
		return false
	}
	s.stopSidecars()
	return true
}
