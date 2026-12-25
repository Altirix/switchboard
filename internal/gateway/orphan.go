package gateway

import (
	"context"
	"time"
)

// This file ends an orphan on the runner of the gateway's host, before its end steps read its files. When a gateway
// crashes, the runner keeps the session's server and sidecars for its grace, and they can still write.

// orphanRetry is the wait before the gateway asks the runner again to end an orphan.
const orphanRetry = 2 * time.Second

// endOrphan waits for the runner, and has it stop what an orphan left there. It reports false when the gateway stops
// first: the session then stays as it is, and the next start finds the orphan again. When the runner does not come back
// in time, the session stays an orphan, so Paused does not read its files without the runner, and the session parks.
// For any other session it does nothing.
func (s *Session) endOrphan(ctx context.Context) bool {
	if !s.orphan.Load() {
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
	for wait.Err() == nil {
		c, err := s.srv.runners.await(wait, LocalRunner)
		if err != nil {
			break
		}
		if err = c.End(ctx, s.endRequest(true)); err == nil {
			s.orphan.Store(false)
			return true
		}
		s.Log().Warn("the runner did not end the orphaned session; trying again", "error", err.Error())
		select {
		case <-time.After(orphanRetry):
		case <-wait.Done():
		}
	}
	return ctx.Err() != nil
}
