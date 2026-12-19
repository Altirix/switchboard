package gateway

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

// These tests put many requests on the gateway at the same time. They look for a hang, a broken cap and a lost
// reply. Each runs with a deadline, so a hang fails the test and does not block the run.

// admitted counts the sessions in the list that are not leaving: the number that admit compares with the cap.
func admitted(s *Server) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, sess := range s.sessions {
		if !sess.leaving() {
			n++
		}
	}
	return n
}

// watchCap checks the admitted count until stop closes, and records the highest count it sees.
func watchCap(s *Server, stop <-chan struct{}) *atomic.Int64 {
	var most atomic.Int64
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if n := int64(admitted(s)); n > most.Load() {
				most.Store(n)
			}
		}
	}()
	return &most
}

// starts sends n initialize requests at the same time and counts the replies by status.
func (e *env) starts(ctx context.Context, n int) (map[int]int, []string) {
	var mu sync.Mutex
	got := map[int]int{}
	var ids []string
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			r, err := e.send(ctx, http.MethodPost, "", initBody)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				e.t.Errorf("initialize: %v", err)
			case r.status == http.StatusOK:
				ids = append(ids, r.header.Get(HeaderSession))
			case len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != CodeSessionLimit:
				e.t.Errorf("initialize = %d %s, want 200 or a session limit", r.status, r.body)
			}
			got[r.status]++
		})
	}
	wg.Wait()
	return got, ids
}

func TestManyStartsAtTheCap(t *testing.T) {
	t.Parallel()
	const limit, clients = 4, 40
	e := newEnv(t, func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.MaxSessions = limit }) })
	stop := make(chan struct{})
	most := watchCap(e.srv, stop)
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	got, _ := e.starts(ctx, clients)
	close(stop)
	if got[http.StatusOK] != limit || got[http.StatusServiceUnavailable] != clients-limit {
		t.Errorf("replies = %v, want %d of 200 and %d of 503", got, limit, clients-limit)
	}
	if m := most.Load(); m > limit {
		t.Errorf("%d sessions were admitted at one time, above the cap of %d", m, limit)
	}
}

func TestManyStartsWithEviction(t *testing.T) {
	t.Parallel()
	const limit, clients, rounds = 3, 12, 4
	e := newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) { k.MaxSessions = limit; k.EvictAfterIdle = conf.Duration(time.Second) })
	})
	stop := make(chan struct{})
	most := watchCap(e.srv, stop)
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	var before []string
	for round := range rounds {
		// Each round makes every session from the round before idle past the limit. The new sessions are not idle,
		// so each round admits exactly the cap.
		e.clock.Add(2 * time.Second)
		got, ids := e.starts(ctx, clients)
		if got[http.StatusOK] != limit {
			t.Errorf("round %d: replies = %v, want %d of 200", round, got, limit)
		}
		for _, sid := range before {
			if d := e.waitEnd(sid); d != "ended: evicted" {
				t.Errorf("round %d: session %s: %q", round, sid, d)
			}
		}
		before = ids
	}
	close(stop)
	if m := most.Load(); m > limit {
		t.Errorf("%d sessions were admitted at one time, above the cap of %d", m, limit)
	}
}

// calls sends tools/call requests on one session until the session ends or ctx ends, and counts the replies.
func (e *env) calls(ctx context.Context, sid string, worker int, replies *atomic.Int64) {
	for i := 0; ; i++ {
		tool := "echo"
		if i%4 == 3 {
			tool = "slow"
		}
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"w%d-%d","method":"tools/call","params":{"name":%q,"arguments":{}}}`, worker, i, tool)
		r, err := e.send(ctx, http.MethodPost, sid, body)
		switch {
		case err != nil:
			e.t.Errorf("call %d on %s: %v", i, sid, err)
			return
		case r.status == http.StatusNotFound:
			return
		case r.status != http.StatusOK || len(r.msgs) != 1:
			e.t.Errorf("call %d on %s = %d %s", i, sid, r.status, r.body)
			return
		}
		replies.Add(1)
		if r.msgs[0].Error != nil {
			// Only a session that ends refuses a call, and the slow tool replies only when its session ends.
			return
		}
	}
}

func TestCallsWhileSessionsEnd(t *testing.T) {
	t.Parallel()
	const sessions, workers = 4, 6
	e := newEnv(t, func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.MaxSessions = sessions }) })
	ids := make([]string, sessions)
	for i := range ids {
		ids[i] = e.open()
	}
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	var replies atomic.Int64
	var wg sync.WaitGroup
	for i, sid := range ids {
		for w := range workers {
			wg.Go(func() { e.calls(ctx, sid, i*workers+w, &replies) })
		}
	}
	waitFor(t, "the first replies", func() bool { return replies.Load() >= sessions*workers })
	// One session ends by a client DELETE and one by the owner. A drain then ends the rest.
	if r := e.doCtx(ctx, http.MethodDelete, ids[0], ""); r.status != http.StatusNoContent {
		t.Errorf("delete = %d %s", r.status, r.body)
	}
	if err := e.srv.EndSession(ids[1], "owner"); err != nil {
		t.Error(err)
	}
	_ = e.srv.Drain("")
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatal("a call did not get a reply before the deadline")
	}
	waitFor(t, "a safe drain", func() bool { return e.srv.Drained("").Safe() })
	e.srv.Resume("")
	e.open()
}
