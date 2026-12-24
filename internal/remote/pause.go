package remote

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file is the pause of a session: its units stand still while the gateway reads the files that they can write.
// git looks at a file, and then opens it by its name. A unit that runs could swap in a link between the two, and git
// would read a file of the gateway's user.

// resumeTries is how often the runner tries to let a unit go on, once each retry.
const resumeTries = 30

// start waits until the session is not paused, and keeps a pause from starting. The caller calls started, once or
// more, when its units run.
func (s *session) start(ctx context.Context) (started func(), err error) {
	select {
	case s.starting <- struct{}{}:
		return sync.OnceFunc(func() { <-s.starting }), nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// resume ends the pause of the session, if there is one.
func (s *session) resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endPause != nil {
		s.endPause()
	}
}

// pause stops the units of a session until the request's body ends, the stream breaks or the session ends.
func (a *Agent) pause(w http.ResponseWriter, r *http.Request) {
	var req PauseRequest
	if err := conf.Decode([]byte(r.Header.Get(HeaderPause)), &req); err != nil || !sessionRE.MatchString(req.Session) {
		a.refuse(w, http.StatusBadRequest, errors.Join(err, errors.New("pause: a session id is required")))
		return
	}
	a.mu.Lock()
	s := a.sessions[req.Session]
	a.mu.Unlock()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if s != nil {
		done, err := s.start(ctx)
		if err != nil {
			return
		}
		defer done()
		s.mu.Lock()
		s.endPause = cancel
		s.mu.Unlock()
		units := a.runningUnits(s)
		defer a.resumeUnits(units)
		for _, u := range units {
			if err := u.pause(ctx); err != nil {
				a.refuse(w, http.StatusConflict, err)
				return
			}
		}
		a.openFolder(s.work())
	}
	w.WriteHeader(http.StatusOK)
	if http.NewResponseController(w).Flush() != nil {
		return
	}
	released := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, r.Body)
		released <- err
	}()
	select {
	case err := <-released:
		if err == nil && ctx.Err() == nil {
			_, _ = io.WriteString(w, pauseHeld)
		}
	case <-ctx.Done():
	}
}

// runningUnits gives the units of a session that run now: its server's and its sidecars'.
func (a *Agent) runningUnits(s *session) []*unit {
	names := a.unitsOf(s)
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*unit, 0, len(names))
	for _, n := range names {
		if u := a.units[n]; u != nil {
			out = append(out, u)
		}
	}
	return out
}

// pause freezes the unit, unless it ends first. The first try may come before systemd has made the unit.
func (u *unit) pause(ctx context.Context) error {
	for {
		err := runner.Pause(u.a.cfg.Systemctl, u.name)
		if err == nil {
			return nil
		}
		select {
		case <-u.done:
			return nil
		case <-ctx.Done():
			return errors.Join(err, context.Cause(ctx))
		case <-time.After(retry):
		}
	}
}

// resumeUnits lets the units go on, also a unit whose freeze failed: systemd may have frozen a part of it.
func (a *Agent) resumeUnits(units []*unit) {
	var wg sync.WaitGroup
	for _, u := range units {
		wg.Go(u.resume)
	}
	wg.Wait()
}

func (u *unit) resume() {
	for range resumeTries {
		err := runner.Resume(u.a.cfg.Systemctl, u.name)
		if err == nil {
			return
		}
		select {
		case <-u.done:
			return
		case <-time.After(retry):
			u.a.log.Error("cannot let the unit go on", "unit", u.name, "error", err.Error())
		}
	}
}

// errPauseBroke says that the units of a session ran before the gateway ended the pause.
var errPauseBroke = errors.New("the runner did not keep the session's processes still")

// Paused runs fn while the units of a session of a shared runner stand still. The context of fn ends when the pause
// breaks, and then Paused gives an error, whatever fn gave.
func (c *Client) Paused(ctx context.Context, session string, fn func(context.Context) error) error {
	body, release := io.Pipe()
	resp, cancel, err := c.stream(ctx, PathPause, HeaderPause, PauseRequest{Session: session}, body)
	if err != nil {
		_ = release.Close()
		return err
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	fnCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	answer := make(chan string, 1)
	go func() {
		b, _ := guard.ReadAll(resp.Body, int64(len(pauseHeld)))
		stop(errPauseBroke)
		answer <- string(b)
	}()
	err = fn(fnCtx)
	_ = release.Close()
	if <-answer != pauseHeld {
		return errors.Join(errPauseBroke, err)
	}
	return err
}
