package relay_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/cap/relay"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

var defaultPushWait = relay.PushWait

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	// No relay runs in these tests: the test writes its reports.
	workspace.SyncWait = 10 * time.Millisecond
	relay.PushWait = 300 * time.Millisecond
	os.Exit(m.Run())
}

type env struct {
	srv   *gateway.Server
	mcp   *mcptest.Client
	state string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("a-secret-of-thirty-two-characters"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `","relay":{"listen":"y","secretFile":"` + secret + `"},
		"kinds":{"code":{"capabilities":["relay","workspace"],"workspace":"git","projects":true,
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, gateway.Options{Capabilities: map[string]gateway.Factory{workspace.Name: workspace.New, relay.Name: relay.New}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddProject(gateway.Project{Name: "app", Kind: "code"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	return &env{srv: srv, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: ts.Client()}, state: state}
}

// save writes a file and saves it. It gives the commit.
func (e *env) save(sid, file string) string {
	e.mcp.T.Helper()
	seq := e.srv.LastEvent()
	e.mcp.OK("app", sid, "write", `{"path":"`+file+`","content":"x"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"`+file+`"}`)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ev, err := e.srv.WaitEvent(ctx, seq, func(ev gateway.Event) bool { return ev.Type == gateway.EventBranchUpdated })
	if err != nil {
		e.mcp.T.Fatal(err)
	}
	return ev.Commit
}

func (e *env) push(sid string) string {
	e.mcp.T.Helper()
	p, _ := e.mcp.Status("app", sid, "relay")["push"].(string)
	return p
}

func (e *env) dirExists(sid string) bool {
	_, err := os.Stat(filepath.Join(e.state, "projects", "app", "sessions", sid))
	return err == nil
}

func TestEndWaitsForThePush(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "?branch=agent/a")
	if got := e.push(sid); got != "nothing published yet" {
		t.Errorf("before a save: %q", got)
	}
	first := e.save(sid, "one")
	if got := e.push(sid); got != "waiting for the relay" {
		t.Errorf("after a save: %q", got)
	}
	e.srv.Emit(gateway.Event{Type: gateway.EventBranchPushed, Project: "app", Branch: "agent/a", Commit: first})
	if got := e.push(sid); got != "pushed" {
		t.Errorf("after the report: %q", got)
	}
	second := e.save(sid, "two")
	if got := e.push(sid); !strings.HasPrefix(got, "an older commit was pushed") {
		t.Errorf("after a second save: %q", got)
	}
	// A report of another branch or project changes nothing.
	e.srv.Emit(gateway.Event{Type: gateway.EventBranchPushed, Project: "other", Branch: "agent/a", Commit: second})
	e.srv.Emit(gateway.Event{Type: gateway.EventBranchPushed, Project: "app", Branch: "agent/b", Commit: second})
	if got := e.push(sid); !strings.HasPrefix(got, "an older commit was pushed") {
		t.Errorf("after other reports: %q", got)
	}
	e.srv.Emit(gateway.Event{Type: gateway.EventBranchPushed, Project: "app", Branch: "agent/a", Commit: second})
	e.mcp.End("app", sid)
	if e.dirExists(sid) {
		t.Error("a pushed session must not be parked")
	}
}

func TestEndParksARefusedPush(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "?branch=agent/r")
	first := e.save(sid, "one")
	e.srv.Emit(gateway.Event{Type: gateway.EventPushRefused, Project: "app", Branch: "agent/r", Commit: first, Detail: "too big"})
	if got := e.push(sid); got != "refused: too big" {
		t.Errorf("refused: %q", got)
	}
	e.save(sid, "two")
	if got := e.push(sid); !strings.HasPrefix(got, "an older commit was refused") {
		t.Errorf("after a new save: %q", got)
	}
	go func() {
		<-time.After(50 * time.Millisecond)
		e.srv.Emit(gateway.Event{Type: gateway.EventPushRefused, Project: "app", Branch: "agent/r", Commit: e.lastCommit(), Detail: "no"})
	}()
	e.mcp.End("app", sid)
	if !e.dirExists(sid) {
		t.Error("a refused session is parked")
	}
}

func (e *env) lastCommit() string {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	commit := ""
	seq := int64(0)
	for {
		ev, err := e.srv.WaitEvent(ctx, seq, func(ev gateway.Event) bool { return ev.Type == gateway.EventBranchUpdated })
		if err != nil {
			return commit
		}
		seq, commit = ev.Seq, ev.Commit
	}
}

func TestEndParksWithoutAReport(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "?branch=agent/q")
	commit := e.save(sid, "one")
	// None of these is the report on this session's commit.
	e.srv.Emit(gateway.Event{Type: gateway.EventBranchPushed, Project: "other", Branch: "agent/q", Commit: commit})
	e.srv.Emit(gateway.Event{Type: gateway.EventBranchPushed, Project: "app", Branch: "agent/z", Commit: commit})
	e.srv.Emit(gateway.Event{Type: gateway.EventBranchPushed, Project: "app", Branch: "agent/q", Commit: "0123456789"})
	e.srv.Emit(gateway.Event{Type: gateway.EventSynced, Project: "app", Branch: "agent/q", Commit: commit})
	e.mcp.End("app", sid)
	if !e.dirExists(sid) {
		t.Error("a session with no report is parked")
	}
}

func TestEndWithNothingPublished(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.mcp.End("app", sid)
	if e.dirExists(sid) {
		t.Error("a session that published nothing has nothing to wait for")
	}
}

func TestPushWaitDefault(t *testing.T) {
	t.Parallel()
	if defaultPushWait != 5*time.Minute {
		t.Errorf("PushWait = %s", defaultPushWait)
	}
}

// A new session waits for the report that answers its own sync request. A late report for an earlier request may
// come from a fetch that started before the remote moved, so the session must not start from it.
//
// Not parallel: it changes workspace.SyncWait, and parallel tests start only after it ends.
func TestASessionWaitsForTheAnswerToItsRequest(t *testing.T) { //nolint:paralleltest // See above.
	old := workspace.SyncWait
	workspace.SyncWait = 10 * time.Second
	defer func() { workspace.SyncWait = old }()
	e := newEnv(t)
	const delay = 300 * time.Millisecond
	seq := e.srv.LastEvent()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := e.srv.WaitEvent(ctx, seq, func(ev gateway.Event) bool { return ev.Type == gateway.EventSyncRequested })
		if err != nil {
			return
		}
		// Two reports that do not answer this request: a timed sync, and the answer to an earlier request.
		e.srv.Emit(gateway.Event{Type: gateway.EventSynced, Project: "app", Commit: "old"})
		e.srv.Emit(gateway.Event{Type: gateway.EventSynced, Project: "app", Commit: "old", Answers: req.Seq - 1})
		t := time.NewTimer(delay)
		defer t.Stop()
		<-t.C
		e.srv.Emit(gateway.Event{Type: gateway.EventSynced, Project: "app", Commit: "new", Answers: req.Seq})
	}()
	begin := time.Now()
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	if got := time.Since(begin); got < delay || got >= workspace.SyncWait {
		t.Errorf("the session started after %s; it must wait for its own answer, %s", got, delay)
	}
}
