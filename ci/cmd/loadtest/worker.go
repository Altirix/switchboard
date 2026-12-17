package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// worker is one client. It opens a session, uses it, lets it go, and starts again, until ctx ends.
type worker struct {
	id    int
	cfg   config
	t     *target
	stats *stats
	rand  *rand.Rand
}

func (w *worker) loop(ctx context.Context) {
	for n := 0; ctx.Err() == nil; n++ {
		sid := w.open(ctx)
		if sid == "" {
			pause(ctx, 20*time.Millisecond)
			continue
		}
		if w.use(ctx, sid, n) {
			w.letGo(ctx, sid)
		}
	}
}

func (w *worker) open(ctx context.Context) string {
	a, err := w.t.send(ctx, http.MethodPost, "", initBody)
	switch {
	case stopped(ctx, err):
		return ""
	case err == nil && a.status == http.StatusOK && a.sid != "":
		w.stats.opened.Add(1)
		return a.sid
	case err == nil && a.status == http.StatusServiceUnavailable && slices.Contains(
		[]int{gateway.CodeSessionLimit, gateway.CodeDraining, gateway.CodeNoMemory}, a.errorCode()):
		w.stats.add(outRefused)
	default:
		w.stats.unexpected("initialize", a, cmpErr(err, errNoSession))
	}
	return ""
}

// use sends calls on a session. It reports whether the session is still live.
func (w *worker) use(ctx context.Context, sid string, n int) bool {
	calls := 1 + w.rand.IntN(w.cfg.CallsPerSession)
	for i := range calls {
		id := fmt.Sprintf(`"w%d-%d-%d"`, w.id, n, i)
		var live bool
		if w.rand.Float64() < w.cfg.SlowShare {
			live = w.slow(ctx, sid, id)
		} else {
			live = w.echo(ctx, sid, id)
		}
		if !live {
			return false
		}
	}
	return true
}

func callBody(id, tool string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"` + tool + `","arguments":{"n":1}}}`
}

func (w *worker) echo(ctx context.Context, sid, id string) bool {
	begin := time.Now()
	a, err := w.t.send(ctx, http.MethodPost, sid, callBody(id, "echo"))
	switch {
	case stopped(ctx, err):
		return false
	case err == nil && a.status == http.StatusOK && a.errorCode() == 0 && len(a.msgs) == 1:
		w.stats.latency(time.Since(begin))
		w.stats.add(outOK)
		return true
	case err == nil && endedUnder(a):
		w.stats.add(outEnded)
	default:
		w.stats.unexpected("echo", a, err)
	}
	return false
}

// slow sends a call that the server holds until it is cancelled, and cancels it after slowCancel.
func (w *worker) slow(ctx context.Context, sid, id string) bool {
	cctx, cancel := context.WithTimeout(ctx, time.Duration(w.cfg.SlowCancel))
	defer cancel()
	a, err := w.t.send(cctx, http.MethodPost, sid, callBody(id, "slow"))
	switch {
	case stopped(ctx, err):
		return false
	case errors.Is(err, context.DeadlineExceeded):
		w.stats.add(outCancelled)
		return true
	case err == nil && endedUnder(a):
		w.stats.add(outEnded)
	default:
		w.stats.unexpected("slow", a, err)
	}
	return false
}

// letGo deletes the session or stops using it, so that the reaper ends it.
func (w *worker) letGo(ctx context.Context, sid string) {
	if w.rand.Float64()*(w.cfg.Endings.Delete+w.cfg.Endings.Drop) >= w.cfg.Endings.Delete {
		w.stats.add(outDropped)
		return
	}
	a, err := w.t.send(ctx, http.MethodDelete, sid, "")
	switch {
	case stopped(ctx, err):
	case err == nil && a.status == http.StatusNoContent:
		w.stats.add(outDeleted)
	case err == nil && endedUnder(a):
		w.stats.add(outEnded)
	default:
		w.stats.unexpected("delete", a, err)
	}
}

func cmpErr(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

func pause(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// load runs the workers for the config's duration, with one drain in the middle. It gives the drain's time, or
// an error when the drain did not finish within the settle limit.
func load(ctx context.Context, cfg config, t *target, st *stats) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Duration))
	defer cancel()
	var wg sync.WaitGroup
	for i := range cfg.Workers {
		w := &worker{id: i, cfg: cfg, t: t, stats: st, rand: rand.New(rand.NewPCG(uint64(i), 1))} //nolint:gosec // Load, not secrets.
		wg.Go(func() { w.loop(ctx) })
	}
	var drained time.Duration
	var err error
	if cfg.Drain {
		pause(ctx, time.Duration(cfg.Duration)/2)
		drained, err = drain(ctx, cfg, t)
	}
	wg.Wait()
	return drained, err
}

// drain drains the gateway, waits until it is safe, and resumes it.
func drain(ctx context.Context, cfg config, t *target) (time.Duration, error) {
	if ctx.Err() != nil {
		return 0, nil
	}
	begin := time.Now()
	if err := t.srv.Drain(""); err != nil {
		return 0, err
	}
	defer t.srv.Resume("")
	if !waitUntil(context.WithoutCancel(ctx), time.Duration(cfg.Limits.Settle), func() bool { return t.srv.Drained("").Safe() }) {
		return 0, fmt.Errorf("the drain did not finish in %s: %+v", time.Duration(cfg.Limits.Settle), t.srv.Drained(""))
	}
	return time.Since(begin), nil
}
