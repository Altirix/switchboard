package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

// waitEnd waits for the session_end event of a session and gives its detail.
func (e *env) waitEnd(sid string) string {
	e.t.Helper()
	ev, err := e.srv.WaitEvent(e.t.Context(), 0, func(ev Event) bool {
		return ev.Type == EventSessionEnd && ev.Session == sid
	})
	must(e.t, err)
	return ev.Detail
}

// refused opens a session that the gateway must refuse, and gives the error.
func (e *env) refused(code int) string {
	e.t.Helper()
	r := e.do(http.MethodPost, "", initBody)
	if r.status != http.StatusServiceUnavailable || len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != code {
		e.t.Fatalf("initialize = %d %s, want 503 with code %d", r.status, r.body, code)
	}
	return r.msgs[0].Error.Message
}

// A handle names a session's folders. A new session with the handle of a live or parked one would share them.
func TestANewSessionWithAHandleInUseIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(_ *Config, o *Options) { o.NewID = func() string { return "SAME" } })
	e.open()
	if msg := e.refused(CodeSessionLimit); !strings.Contains(msg, "handle is in use") {
		t.Errorf("refusal = %q", msg)
	}
}

func TestEvictTheIdlest(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) { k.MaxSessions = 2; k.EvictAfterIdle = conf.Duration(30 * time.Second) })
	})
	older := e.open()
	e.clock.Add(40 * time.Second)
	newer := e.open()
	e.clock.Add(30 * time.Second)
	// Both sessions are idle for the limit or more. The older one is idle longest.
	third := e.open()
	if got := e.waitEnd(older); got != "ended: evicted" {
		t.Errorf("older session: %q", got)
	}
	if e.srv.session(newer) == nil || e.srv.session(third) == nil {
		t.Error("the newer sessions must stay")
	}
}

// An evicted session that has ended, but that its end path has not yet removed from the list, is not counted. Its
// end path waits for the server's lock, which admit holds: counting it made admit pick it again without end.
func TestAnEndedSessionIsNotCounted(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.MaxSessions = 1 }) })
	for _, final := range []State{StateEnded, StateParked} {
		sid := e.open()
		s := e.srv.session(sid)
		s.mu.Lock()
		s.state = final
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		r, err := e.send(ctx, http.MethodPost, "", initBody)
		cancel()
		if err != nil || r.status != http.StatusOK {
			t.Fatalf("a new session beside a session in state %s: %d, %v", final, r.status, err)
		}
		e.srv.remove(sid)
		e.srv.remove(r.header.Get(HeaderSession))
	}
}

func TestRefuseWhenNoneIsIdle(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) { k.MaxSessions = 2; k.EvictAfterIdle = conf.Duration(time.Minute) })
	})
	e.open()
	e.clock.Add(20 * time.Second)
	e.open()
	e.clock.Add(15 * time.Second)
	msg := e.refused(CodeSessionLimit)
	for _, want := range []string{"project p has its limit of 2 sessions", "tester on p (idle 15s); tester on p (idle 35s)", "Try again in 25s"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not say %q", msg, want)
		}
	}
	e.clock.Add(25 * time.Second)
	e.open()
}

func TestMemoryBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.MemoryBudget = 3 << 20
		editKind(c, func(k *Kind) { k.MaxSessions = 5; k.MemoryReserve = 1 << 20 })
	})
	for range 3 {
		e.open()
	}
	msg := e.refused(CodeNoMemory)
	if !strings.Contains(msg, "the sessions reserve the memory budget of 3 MiB") || !strings.Contains(msg, "Try again in 5m0s") {
		t.Errorf("refusal %q", msg)
	}
}

// An agent may be in no scope of another project. A refusal must not name the clients or branches of that project.
func TestARefusalDoesNotNameTheSessionsOfAnotherProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.MemoryBudget = 1 << 20
		editKind(c, func(k *Kind) { k.MemoryReserve = 1 << 20 })
		c.Kinds["q"] = c.Kinds["p"]
	})
	e.url = e.http.URL + "/q/mcp"
	if r := e.do(http.MethodPost, "", strings.Replace(initBody, `"name":"tester"`, `"name":"secret-agent"`, 1)); r.status != http.StatusOK {
		t.Fatalf("initialize in q = %d %s", r.status, r.body)
	}
	e.url = e.http.URL + "/p/mcp"

	msg := e.refused(CodeNoMemory)

	if strings.Contains(msg, "secret-agent") || !strings.Contains(msg, "Live: 1 of other projects.") {
		t.Errorf("refusal %q, want only a count of the session in q", msg)
	}
}

// A reserve above the whole budget never fits. The gateway refuses at once and ends no idle session for it. A
// config that LoadConfig reads cannot hold such a kind, but New takes a Config as it is.
func TestReserveOverBudgetEvictsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.MemoryBudget = 7 << 20
		editKind(c, func(k *Kind) {
			k.MaxSessions = 10
			k.EvictAfterIdle = conf.Duration(time.Second)
			k.MemoryReserve = 1 << 20
		})
	})
	a, b := e.open(), e.open()
	e.clock.Add(time.Minute)
	e.srv.mu.Lock()
	for _, k := range e.srv.kinds {
		k.MemoryReserve = 8 << 20
	}
	e.srv.mu.Unlock()
	msg := e.refused(CodeNoMemory)
	if !strings.Contains(msg, "kind p reserves 8 MiB, above the whole memory budget of 7 MiB") || strings.Contains(msg, "Try again") {
		t.Errorf("refusal %q", msg)
	}
	for _, sid := range []string{a, b} {
		if s := e.srv.session(sid); s == nil || s.leaving() {
			t.Errorf("idle session %s was evicted for a session that can never start", sid)
		}
	}
}

// With no session in the scope, no eviction can free the place: the refusal names no time to try again.
func TestRefusalWithNoSessionNamesNoTime(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	msg := e.srv.refusal(CodeNoMemory, &Session{project: e.srv.project("p")}, nil).Error()
	if strings.Contains(msg, "Try again") || !strings.Contains(msg, "No live session holds it") {
		t.Errorf("refusal %q", msg)
	}
}

// A reserve equal to the whole budget fits once.
func TestReserveEqualToTheBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.MemoryBudget = 1 << 20
		editKind(c, func(k *Kind) { k.MaxSessions = 5; k.MemoryReserve = 1 << 20 })
	})
	e.open()
}

func TestNoBudgetNoMemoryLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.MemoryReserve = 1 << 20 }) })
	e.open()
	e.open()
}

func TestDrainStatusSafe(t *testing.T) {
	t.Parallel()
	for d, want := range map[DrainStatus]bool{
		{Draining: true}: true, {}: false, {Draining: true, Live: 1}: false, {Draining: true, Parked: 1}: false,
	} {
		if d.Safe() != want {
			t.Errorf("%+v.Safe() = %v", d, !want)
		}
	}
}

func TestDrain(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	_ = e.srv.Drain("")
	if got := e.waitEnd(sid); got != "ended: drain" {
		t.Errorf("drained session: %q", got)
	}
	if !strings.Contains(e.refused(CodeDraining), "draining") {
		t.Error("the refusal must say that the gateway drains")
	}
	if got := e.srv.Drained(""); got != (DrainStatus{Draining: true}) {
		t.Errorf("Drained = %+v", got)
	}
	e.srv.Resume("")
	e.open()
	if got := e.srv.Drained(""); got != (DrainStatus{Live: 1}) {
		t.Errorf("Drained after resume = %+v", got)
	}
}

func TestDrainProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	if err := e.srv.Drain("nope"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("drain of an unknown project: %v", err)
	}
	must(t, e.srv.Drain("p"))
	if got := e.waitEnd(sid); got != "ended: drain" {
		t.Errorf("drained session: %q", got)
	}
	if !strings.Contains(e.refused(CodeDraining), "project p is draining") {
		t.Error("the refusal must name the project that drains")
	}
	if got := e.srv.Drained("p"); got != (DrainStatus{Draining: true}) || !got.Safe() {
		t.Errorf("Drained(p) = %+v", got)
	}
	if e.srv.Drained("").Draining {
		t.Error("a project drain must not drain the host")
	}
	_ = e.srv.Drain("")
	if got := e.srv.Drained("p"); !got.HostDrains {
		t.Errorf("Drained(p) while the host drains = %+v", got)
	}
	e.srv.Resume("")
	e.srv.Resume("p")
	e.open()
	if got := e.srv.Drained("p"); got != (DrainStatus{Live: 1}) {
		t.Errorf("Drained(p) after resume = %+v", got)
	}
}

func TestSessionAudit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.srv.session(sid).end("test")
	got := e.srv.AuditTail(10, nil)
	if len(got) != 2 || got[0].Action != "session.end" || got[0].Detail != "test" || got[0].Actor != "client:tester" ||
		got[1].Action != "session.start" || got[1].Session != sid || got[1].Project != "p" {
		t.Errorf("audit = %+v", got)
	}
}
