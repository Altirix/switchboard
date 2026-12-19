package gateway

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

// parkedEnv gives a gateway with the given parkedRetention, nil for the default, and one session that ended parked.
func parkedEnv(t *testing.T, retention *conf.Duration) (*env, string) {
	t.Helper()
	f := &fakeCap{endErr: errors.New("push refused")}
	e := newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) { k.Capabilities = []string{"workspace"}; k.Workspace = "scratch" })
		o.Capabilities = workspaceFactory(f, nil)
		c.ParkedRetention = retention
	})
	sid := e.open()
	e.tool(sid, "whoami")
	e.srv.session(sid).end("test")
	return e, sid
}

func TestAParkedSessionSaysWhenTheGatewayDeletesIt(t *testing.T) {
	t.Parallel()
	e, sid := parkedEnv(t, nil)

	info, err := e.srv.SessionByID(sid)

	if err != nil || !info.DeleteAfter.Equal(info.Ended.Add(DefaultParkedRetention)) {
		t.Errorf("ended %s, delete after %s, %v; want a week after the end", info.Ended, info.DeleteAfter, err)
	}
}

func TestAParkedSessionIsKeptUntilItsTime(t *testing.T) {
	t.Parallel()
	e, sid := parkedEnv(t, nil)
	e.clock.Add(DefaultParkedRetention - time.Second)

	e.srv.Reap()

	if _, err := e.srv.SessionByID(sid); err != nil {
		t.Errorf("a parked session went before its time: %v", err)
	}
}

func TestAParkedSessionIsDeletedAtItsTime(t *testing.T) {
	t.Parallel()
	e, sid := parkedEnv(t, nil)
	dir := filepath.Join(e.cfg.StateDir, "projects", "p", "sessions", sid)
	e.clock.Add(DefaultParkedRetention)

	e.srv.Reap()

	if _, err := e.srv.SessionByID(sid); !errors.Is(err, ErrNoSession) {
		t.Errorf("the session is still there: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its directory is still there: %v", err)
	}
}

func TestTheGatewayAuditsTheDeletionOfAParkedSession(t *testing.T) {
	t.Parallel()
	e, sid := parkedEnv(t, nil)
	e.clock.Add(DefaultParkedRetention)

	e.srv.Reap()

	got := e.srv.AuditTail(10, func(a AuditEntry) bool { return a.Action == "session.discard" })
	if len(got) != 1 || got[0].Actor != "gateway" || got[0].Session != sid || got[0].Result != "ok" ||
		!strings.Contains(got[0].Detail, "parked longer than 168h") {
		t.Errorf("audit = %+v", got)
	}
}

func TestAZeroRetentionKeepsAParkedSession(t *testing.T) {
	t.Parallel()
	zero := conf.Duration(0)
	e, sid := parkedEnv(t, &zero)
	e.clock.Add(100 * DefaultParkedRetention)

	e.srv.Reap()

	if info, err := e.srv.SessionByID(sid); err != nil || !info.DeleteAfter.IsZero() {
		t.Errorf("parked = %+v, %v; want it kept, with no time to delete it", info, err)
	}
}

func TestARetentionBelowZeroIsRefused(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","parkedRetention":"-1h","kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))

	if err == nil || !strings.Contains(err.Error(), "parkedRetention -1h0m0s is below zero") {
		t.Errorf("err = %v", err)
	}
}

// After a restart, a parked session keeps the time that its end gave it, not a week from the restart.
func TestARecoveredParkedSessionKeepsItsTime(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ended := e.clock.Now().Add(-6 * 24 * time.Hour)
	parked, err := json.Marshal(SessionInfo{Status: Status{Session: "S0001", Project: "p", State: StateParked}, Reason: "idle", Ended: ended})
	must(t, err)
	e.sessionDir("p", "S0001", map[string]string{"parked.json": string(parked)})

	_, err = e.srv.Recover()

	info, _ := e.srv.SessionByID("S0001")
	if err != nil || !info.DeleteAfter.Equal(ended.Add(DefaultParkedRetention)) {
		t.Errorf("delete after %s, %v; want a week after %s", info.DeleteAfter, err, ended)
	}
}

func TestAConfigCanKeepParkedSessions(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","parkedRetention":"0s","kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))

	if err != nil || c.ParkedRetention == nil || *c.ParkedRetention != 0 {
		t.Errorf("parkedRetention = %v, %v; want 0s, which keeps parked sessions", c.ParkedRetention, err)
	}
}
