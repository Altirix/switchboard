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
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/testmcp"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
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
	book  *relay.Book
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
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"},
			"plain":{"capabilities":["workspace"],"workspace":"git","projects":true,
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	st := gatewaytest.State(t, state)
	book := relay.NewBook(st)
	srv, err := gateway.New(cfg, gateway.Options{State: st, Relay: book, Capabilities: map[string]gateway.Factory{workspace.Name: workspace.New, relay.Name: relay.New(book)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []gateway.Project{{Name: "app", Kind: "code"}, {Name: "p", Kind: "plain"}} {
		if _, err := srv.AddProject(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	return &env{srv: srv, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}, state: state, book: book}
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
	e.report(relayapi.Report{Type: relayapi.ReportPushed, Project: "app", Branch: "agent/a", Commit: first})
	if got := e.push(sid); got != "pushed" {
		t.Errorf("after the report: %q", got)
	}
	second := e.save(sid, "two")
	if got := e.push(sid); !strings.HasPrefix(got, "an older commit was pushed") {
		t.Errorf("after a second save: %q", got)
	}
	// A report of another branch or project changes nothing.
	e.report(relayapi.Report{Type: relayapi.ReportPushed, Project: "other", Branch: "agent/a", Commit: second})
	e.report(relayapi.Report{Type: relayapi.ReportPushed, Project: "app", Branch: "agent/b", Commit: second})
	if got := e.push(sid); !strings.HasPrefix(got, "an older commit was pushed") {
		t.Errorf("after other reports: %q", got)
	}
	e.report(relayapi.Report{Type: relayapi.ReportPushed, Project: "app", Branch: "agent/a", Commit: second})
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
	e.report(relayapi.Report{Type: relayapi.ReportRefused, Project: "app", Branch: "agent/r", Commit: first, Detail: "too big"})
	if got := e.push(sid); got != "refused: too big" {
		t.Errorf("refused: %q", got)
	}
	e.save(sid, "two")
	if got := e.push(sid); !strings.HasPrefix(got, "an older commit was refused") {
		t.Errorf("after a new save: %q", got)
	}
	go func() {
		<-time.After(50 * time.Millisecond)
		e.report(relayapi.Report{Type: relayapi.ReportRefused, Project: "app", Branch: "agent/r", Commit: e.lastCommit(), Detail: "no"})
	}()
	e.mcp.End("app", sid)
	if !e.dirExists(sid) {
		t.Error("a refused session is parked")
	}
}

// The relay refuses a branch name with no commit. The refusal answers the session's last commit.
func TestARefusedBranchNameParksAtOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "?branch=agent/n")
	e.save(sid, "one")
	e.report(relayapi.Report{Type: relayapi.ReportRefused, Project: "app", Branch: "agent/n", Detail: "bad name"})
	if got := e.push(sid); got != "refused: bad name" {
		t.Errorf("refused: %q", got)
	}
	e.mcp.End("app", sid)
	if got := e.srv.Sessions("app"); len(got) != 1 || !strings.Contains(got[0].Error, "refused") || !strings.Contains(got[0].Error, "bad name") {
		t.Errorf("sessions = %+v", got)
	}
}

// report gives the gateway a report of the relay. A report on a project that does not use the relay is refused, and
// changes nothing.
func (e *env) report(r relayapi.Report) {
	err := e.srv.Report(context.Background(), r)
	if err != nil && r.Project == "app" {
		e.mcp.T.Errorf("report %+v: %v", r, err)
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
	e.report(relayapi.Report{Type: relayapi.ReportPushed, Project: "other", Branch: "agent/q", Commit: commit})
	e.report(relayapi.Report{Type: relayapi.ReportPushed, Project: "app", Branch: "agent/z", Commit: commit})
	e.report(relayapi.Report{Type: relayapi.ReportPushed, Project: "app", Branch: "agent/q", Commit: "0123456789"})
	e.report(relayapi.Report{Type: relayapi.ReportSynced, Project: "app", Branch: "agent/q", Commit: commit})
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
