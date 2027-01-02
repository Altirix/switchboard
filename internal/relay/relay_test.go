package relay_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/cap/services"

	"github.com/Altirix/switchboard/internal/wire/relayapi"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/relay"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Commands{"read-only-host": readOnlyHost, "silent": silent})
	testmcp.MainIfChild()
	// A test that fails must not wait five minutes for a report in its cleanup.
	relaycap.PushWait = 20 * time.Second
	os.Exit(m.Run())
}

const (
	wait   = 30 * time.Second
	secret = "a-secret-of-thirty-two-characters"
)

var git = gitx.Git{}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git.Run(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// switchable is a handler that a test can replace, for a gateway restart behind one address.
type switchable struct{ h atomic.Pointer[http.Handler] }

func (s *switchable) ServeHTTP(w http.ResponseWriter, r *http.Request) { (*s.h.Load()).ServeHTTP(w, r) }

func (s *switchable) set(h http.Handler) { s.h.Store(&h) }

// world is a gateway with its relay API, a relay, and a bare repository as the remote.
type world struct {
	t     *testing.T
	srv   *gateway.Server
	gwCfg gateway.Config
	// svc is the services of the gateway that runs now.
	svc    *services.Services
	mcpH   switchable
	apiH   switchable
	mcp    *mcptest.Client
	api    *httptest.Server
	remote string
	seed   string
	state  string
	log    *mcptest.LogBuffer
	cfg    relay.Config
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	w := &world{t: t, remote: filepath.Join(dir, "remote.git"), seed: filepath.Join(dir, "seed"), state: filepath.Join(dir, "state"), log: &mcptest.LogBuffer{}}
	run(t, dir, "init", "--quiet", "--bare", w.remote)
	run(t, dir, "init", "--quiet", w.seed)
	w.commitToRemote("main", "README", "hello\n")
	secretFile := filepath.Join(dir, "secret")
	if err := os.WriteFile(secretFile, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":` + quote(w.state) + `,
		"relay":{"listen":"y","secretFile":` + quote(secretFile) + `},
		"kinds":{"code":{"capabilities":["workspace","relay","store","units"],"workspace":"git","projects":true,
			"units":{"samples":{"paths":["notes/{sha8}/"]}},
			"server":{"command":[` + quote(os.Args[0]) + `],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	w.gwCfg = cfg
	w.startGateway()
	if _, err := w.srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "code", Repo: w.remote}); err != nil {
		t.Fatal(err)
	}
	w.api = httptest.NewServer(&w.apiH)
	t.Cleanup(w.api.Close)
	ts := httptest.NewServer(&w.mcpH)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { w.srv.Shutdown() })
	w.mcp = &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}
	w.cfg, err = relay.ParseConfig([]byte(`{"gateway":` + quote(w.api.URL) + `,"secretFile":` + quote(secretFile) + `,"stateDir":` + quote(filepath.Join(dir, "relay")) + `}`))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// startGateway starts a gateway on the world's config and puts it behind the world's addresses.
func (w *world) startGateway() {
	w.t.Helper()
	w.apiH.set(w.newGateway())
}

// newGateway starts a gateway for MCP clients and gives its relay API, which the relay does not see until the test
// sets it.
func (w *world) newGateway() http.Handler {
	w.t.Helper()
	st := gatewaytest.State(w.t, w.state)
	w.svc = services.New(&w.gwCfg, st, nil)
	srv, err := gateway.New(w.gwCfg, w.svc.Options(gateway.Options{Log: slog.New(slog.NewTextHandler(w.log, nil)), State: st}))
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		w.t.Fatal(err)
	}
	api, err := srv.NewRelayAPI()
	if err != nil {
		w.t.Fatal(err)
	}
	api.Poll = 200 * time.Millisecond
	w.srv = srv
	w.mcpH.set(srv)
	return api
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }

// startRelay runs a relay until the test ends, or until the test calls the stop function that it gives.
func (w *world) startRelay() (stop func()) {
	w.t.Helper()
	r, err := relay.New(w.cfg, slog.New(slog.NewTextHandler(w.log, nil)))
	if err != nil {
		w.t.Fatal(err)
	}
	r.Retry = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			w.t.Error(err)
		}
	})
	w.t.Cleanup(func() {
		// The gateway ends its sessions first, so their end paths get the relay's reports and do not wait.
		w.srv.Shutdown()
		stop()
	})
	return stop
}

// commitToRemote commits one file in the seed and pushes it to a branch of the remote. It gives the commit.
func (w *world) commitToRemote(branch, file, content string) string {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.seed, file), []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
	run(w.t, w.seed, "add", file)
	run(w.t, w.seed, "commit", "--quiet", "-m", "change "+file)
	run(w.t, w.seed, "push", "--quiet", w.remote, "HEAD:refs/heads/"+branch)
	return run(w.t, w.seed, "rev-parse", "HEAD")
}

// remoteTip gives the remote's commit of a branch, or "".
func (w *world) remoteTip(branch string) string {
	w.t.Helper()
	id, err := git.RevParse(context.Background(), w.remote, "refs/heads/"+branch)
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) waitFor(what string, cond func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			w.t.Fatalf("timed out waiting for %s\nlog:\n%s", what, w.log.String())
		}
		<-time.After(20 * time.Millisecond)
	}
}

// save opens a session on branch, writes one file and saves it. It gives the session id.
func (w *world) save(branch, path, content string) string {
	w.t.Helper()
	sid := w.mcp.Open("app", "?branch="+branch)
	w.mcp.OK("app", sid, "write", `{"path":"`+path+`","content":"`+content+`"}`)
	w.saved(sid, path)
	return sid
}

// saved saves the session's work and wants a new commit, so a test does not wait for a push of nothing.
func (w *world) saved(sid, message string) {
	w.t.Helper()
	if out := w.mcp.OK("app", sid, "workspace_save", `{"message":"`+message+`"}`); !strings.HasPrefix(out, "Saved ") {
		w.t.Fatalf("save = %q", out)
	}
}

// waitPush waits until the relay's push status of a session satisfies ok.
func (w *world) waitPush(what, sid string, ok func(push string) bool) {
	w.t.Helper()
	w.waitFor(what, func() bool {
		push, _ := w.mcp.Status("app", sid, "relay")["push"].(string)
		return ok(push)
	})
}

func pushed(push string) bool { return push == "pushed" }

func (w *world) sessionDir(sid string) string {
	return filepath.Join(w.state, "projects", "app", "sessions", sid)
}

// head is the commit of the session's branch, from its git directory in the private directory.
func (w *world) head(sid string) string {
	w.t.Helper()
	return run(w.t, filepath.Join(w.state, "projects", "app", "private", sid, "git"), "rev-parse", "HEAD")
}

func TestSaveAndEndArePushed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.startRelay()
	sid := w.save("agent/feature", "a.txt", "a")
	head := w.head(sid)
	w.waitFor("the save on the remote", func() bool { return w.remoteTip("agent/feature") == head })
	w.waitPush("the push report", sid, pushed)
	w.mcp.OK("app", sid, "write", `{"path":"b.txt","content":"b"}`)
	w.mcp.End("app", sid)
	if got := run(t, w.remote, "show", "refs/heads/agent/feature:b.txt"); got != "b" {
		t.Errorf("the WIP commit must be on the remote when the end path is done: b.txt = %q", got)
	}
	if _, err := os.Stat(w.sessionDir(sid)); !os.IsNotExist(err) {
		t.Errorf("the session directory must go after the push: %v", err)
	}
	if got := run(t, w.remote, "log", "-1", "--format=%s", "refs/heads/agent/feature"); !strings.HasPrefix(got, "WIP: session ") {
		t.Errorf("remote tip = %q", got)
	}
}

func TestNewSessionsStartFromTheRemotesBase(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.startRelay()
	first := w.mcp.Open("app", "")
	w.mcp.OK("app", first, "whoami", `{}`)
	// The session starts at main's commit, but it published nothing.
	if got := w.mcp.Status("app", first, "relay")["push"]; got != "nothing published yet" {
		t.Errorf("push = %v", got)
	}
	w.mcp.End("app", first)
	w.commitToRemote("main", "NEWS", "new\n")
	seq := w.srv.LastEvent()
	sid := w.mcp.Open("app", "")
	w.mcp.OK("app", sid, "whoami", `{}`)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	main := w.remoteTip("main")
	if _, err := w.srv.WaitEvent(ctx, seq, func(e gateway.Event) bool { return e.Type == gateway.EventSynced && e.Commit == main }); err != nil {
		t.Errorf("the relay must report main's new commit %s: %v\n%s", main, err, w.log.String())
	}
	if b, err := os.ReadFile(filepath.Join(w.sessionDir(sid), "work", "NEWS")); err != nil || string(b) != "new\n" {
		t.Errorf("the session must start from the remote's new main: %q, %v", b, err)
	}
}

func TestTheGateRefusesALargeBlob(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.startRelay()
	sid := w.save("agent/big", "big.bin", strings.Repeat("x", 2<<20))
	w.waitPush("the refusal", sid, func(push string) bool { return strings.HasPrefix(push, "refused: push refused (blob-too-large)") })
	w.mcp.End("app", sid)
	if tip := w.remoteTip("agent/big"); tip != "" {
		t.Errorf("the remote must not have the branch: %s", tip)
	}
	if _, err := os.Stat(filepath.Join(w.sessionDir(sid), "work", "big.bin")); err != nil {
		t.Errorf("a refused session is parked and keeps its clone: %v", err)
	}
}

// A link inside the tree is pushed. A link that leaves the tree is refused.
func TestTheGateRefusesASymlinkThatLeavesTheTree(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.startRelay()
	sid := w.mcp.Open("app", "?branch=agent/links")
	w.mcp.OK("app", sid, "write", `{"path":"a.txt","content":"a"}`)
	work := filepath.Join(w.sessionDir(sid), "work")
	if err := os.Symlink("a.txt", filepath.Join(work, "in")); err != nil {
		t.Fatal(err)
	}
	w.saved(sid, "in")
	w.waitPush("the push of a link inside the tree", sid, pushed)
	if err := os.Symlink("../../../../relay-secret", filepath.Join(work, "out")); err != nil {
		t.Fatal(err)
	}
	w.saved(sid, "out")
	w.waitPush("the refusal", sid, func(push string) bool {
		return strings.HasPrefix(push, `refused: push refused (bad-symlink): "out" links to "../../../../relay-secret"`)
	})
}

// A session that holds no unit may still not change the remote's CI: a workflow runs with the remote's rights.
func TestTheGateRefusesAWorkflow(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.startRelay()
	sid := w.mcp.Open("app", "?branch=agent/ci")
	w.mcp.OK("app", sid, "write", `{"path":".github/workflows/x.yml","content":"on: push"}`)
	w.saved(sid, ".github/workflows/x.yml")
	w.waitPush("the refusal", sid, func(push string) bool {
		return strings.HasPrefix(push, `refused: push refused (infra-path): ".github/workflows/x.yml"`)
	})
}

// Not parallel: it changes workspace.SyncWait, and parallel tests start only after it ends.
//
//nolint:paralleltest // See above.
func TestARelayThatStartsLateFindsEveryBranch(t *testing.T) {
	old := workspace.SyncWait
	workspace.SyncWait = 100 * time.Millisecond
	defer func() { workspace.SyncWait = old }()
	w := newWorld(t)
	// No relay yet: the save waits in the cache.
	sid := w.save("agent/late", "l.txt", "l")
	if tip := w.remoteTip("agent/late"); tip != "" {
		t.Fatalf("pushed without a relay: %s", tip)
	}
	w.startRelay()
	head := w.head(sid)
	w.waitFor("the late push", func() bool { return w.remoteTip("agent/late") == head })
	w.waitPush("the push report", sid, pushed)
}

func TestAGatewayRestart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.startRelay()
	first := w.mcp.Open("app", "?branch=agent/before")
	w.mcp.OK("app", first, "write", `{"path":"a.txt","content":"a"}`)
	w.mcp.End("app", first)
	w.srv.Shutdown()
	w.startGateway()
	sid := w.save("agent/after", "b.txt", "b")
	head := w.head(sid)
	w.waitFor("the push after the restart", func() bool { return w.remoteTip("agent/after") == head })
	w.waitPush("the push report", sid, pushed)
}

// A session of a new gateway run can ask for a sync while the relay cannot reach the gateway. The command waits in the
// outbox, and the relay answers it when it is back, so the session does not wait for the sync to time out.
func TestARequestMadeBeforeTheRelaySeesARestartIsAnswered(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.startRelay()
	w.waitFor("the relay's first sync", func() bool { return strings.Contains(w.log.String(), "type=synced") })
	w.apiH.set(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusServiceUnavailable) }))
	w.srv.Shutdown()
	api, srv := w.newGateway(), w.srv
	// The relay sees the new run only once the session's request is in its log.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		for after := int64(0); ctx.Err() == nil; {
			cmds, _ := srv.State().WaitOutbox(ctx, after)
			for _, c := range cmds {
				if c.Type == relayapi.CommandSync {
					w.apiH.set(api)
					return
				}
				after = c.ID
			}
		}
	}()

	w.mcp.Open("app", "?branch=agent/after")

	if strings.Contains(w.log.String(), "did not sync the cache in time") {
		t.Error("the session waited for a sync that the relay did not answer")
	}
}

func TestADivergedRemoteBranchIsRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	// The remote has agent/x with a commit that the session does not have.
	run(t, w.seed, "checkout", "--quiet", "-b", "other")
	other := w.commitToRemote("agent/x", "other.txt", "o")
	w.startRelay()
	sid := w.save("agent/x", "x.txt", "x")
	w.waitPush("the refusal", sid, func(push string) bool { return strings.HasPrefix(push, "refused: push refused (non-fast-forward)") })
	if w.remoteTip("agent/x") != other {
		t.Error("the remote branch must not move")
	}
}

// deleteOnRemote deletes a branch of the remote, as the owner does on the git host.
func (w *world) deleteOnRemote(branch string) {
	w.t.Helper()
	run(w.t, w.remote, "update-ref", "-d", "refs/heads/"+branch)
}

// The cache keeps a branch that the owner deleted on the remote, and the relay looks at each branch of the cache at
// every sync. It does not push the branch back. A new commit is new work, so it brings the branch back.
func TestABranchDeletedOnTheRemoteStaysDeletedUntilANewCommit(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	stop := w.startRelay()
	sid := w.save("agent/done", "a.txt", "a")
	w.waitPush("the push", sid, pushed)
	stop()
	w.deleteOnRemote("agent/done")
	seq := w.srv.LastEvent()
	w.startRelay() // It looks at every branch at its start, as at each sync.
	w.waitReport(seq, "agent/done", relayapi.ReportPushed)
	if tip := w.remoteTip("agent/done"); tip != "" {
		t.Errorf("the relay pushed the deleted branch back: %s", tip)
	}

	w.mcp.OK("app", sid, "write", `{"path":"b.txt","content":"b"}`)
	w.saved(sid, "more work")

	head := w.head(sid)
	w.waitFor("the new commit on the remote", func() bool { return w.remoteTip("agent/done") == head })
}

// waitReport waits for a report of the relay on a branch, after the event seq.
func (w *world) waitReport(seq int64, branch, kind string) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), wait)
	defer cancel()
	if _, err := w.srv.WaitEvent(ctx, seq, func(e gateway.Event) bool { return e.Type == kind && e.Branch == branch }); err != nil {
		w.t.Fatalf("no %s report on %s: %v\n%s", kind, branch, err, w.log.String())
	}
}

// A new repo of a project with the name and the branch of an old one has not had the branch, so the relay pushes it.
func TestABranchThatAnotherRemoteHadIsPushed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	stop := w.startRelay()
	sid := w.save("agent/moved", "a.txt", "a")
	w.waitPush("the push", sid, pushed)
	head := w.head(sid)
	w.mcp.End("app", sid)
	stop()
	moved := w.remote + ".new"
	run(t, w.seed, "clone", "--quiet", "--bare", "--single-branch", "--branch", "main", w.remote, moved)
	if _, _, err := w.srv.UpdateProject(t.Context(), "app", gateway.ProjectChange{Repo: &moved}); err != nil {
		t.Fatal(err)
	}
	w.remote = moved
	cache := filepath.Join(w.state, "projects", "app", "cache.git")
	if err := gitx.EnsureBare(t.Context(), git, cache); err != nil {
		t.Fatal(err)
	}
	retired, err := filepath.Glob(filepath.Join(w.state, "projects", "app", "cache.git.replaced-*"))
	if err != nil || len(retired) != 1 {
		t.Fatalf("retired caches = %v, %v", retired, err)
	}
	// The owner brings the branch over by hand.
	run(t, cache, "fetch", "--quiet", retired[0], "refs/heads/agent/moved:refs/heads/agent/moved")

	w.startRelay()

	w.waitFor("the branch on the new remote", func() bool { return w.remoteTip("agent/moved") == head })
}

// The relay reads the base branch for the machinery from the remote, or from its own config.
func TestTheRelaysBaseBranch(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		config map[string]string
		want   string
	}{
		"the remote's default branch": {nil, `(the relay compares it with branch "main", not with the project's base branch "develop"`},
		"the relay's config":          {map[string]string{"dev": "develop"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			if err := os.MkdirAll(filepath.Join(w.seed, ".github"), 0o750); err != nil {
				t.Fatal(err)
			}
			w.commitToRemote("develop", ".github/ci.yml", "develop")
			w.cfg.BaseBranches = tt.config
			if _, err := w.srv.AddProject(t.Context(), gateway.Project{Name: "dev", Kind: "code", Repo: w.remote, BaseBranch: "develop"}); err != nil {
				t.Fatal(err)
			}
			seq := w.srv.LastEvent()
			w.startRelay()
			sid := w.mcp.Open("dev", "?branch=agent/x")
			w.mcp.OK("dev", sid, "write", `{"path":"a.txt","content":"a"}`)
			w.mcp.OK("dev", sid, "workspace_save", `{"message":"a"}`)
			ctx, cancel := context.WithTimeout(t.Context(), wait)
			defer cancel()

			ev, err := w.srv.WaitEvent(ctx, seq, func(e gateway.Event) bool {
				return e.Branch == "agent/x" && e.Commit != "" && e.Type != gateway.EventBranchUpdated
			})

			if err != nil || (ev.Type == relayapi.ReportPushed) != (tt.want == "") || !strings.Contains(ev.Detail, tt.want) {
				t.Errorf("report = %+v, %v", ev, err)
			}
		})
	}
}

func TestARemoteThatRefusesThePush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	run(t, w.remote, "config", "receive.maxInputSize", "10")
	w.startRelay()
	sid := w.save("agent/y", "y.txt", "y")
	w.waitPush("the failed push", sid, func(push string) bool {
		return strings.HasPrefix(push, "refused: git ") && strings.Contains(push, "push")
	})
}

func TestAPolicyRefusalAndANewProject(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.cfg.SSHCommand = "ssh -o BatchMode=yes"
	w.cfg.SSHCommands = map[string]string{"app": "ssh -o BatchMode=yes -o IdentitiesOnly=yes"}
	if _, err := w.srv.AddProject(t.Context(), gateway.Project{Name: "locked", Kind: "code", Repo: w.remote, Protected: []string{"agent/locked"}}); err != nil {
		t.Fatal(err)
	}
	// A branch in the cache that no session may push, as if written by hand.
	cache := filepath.Join(w.state, "projects", "locked", "cache.git")
	if err := gitx.EnsureBare(context.Background(), git, cache); err != nil {
		t.Fatal(err)
	}
	run(t, cache, "fetch", "--quiet", w.remote, "refs/heads/main:refs/heads/agent/locked")
	seq := w.srv.LastEvent()
	w.startRelay()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ev, err := w.srv.WaitEvent(ctx, seq, func(e gateway.Event) bool { return e.Type == relayapi.ReportRefused && e.Project == "locked" })
	if err != nil || !strings.Contains(ev.Detail, `no session may push "agent/locked"`) {
		t.Errorf("refusal = %+v, %v", ev, err)
	}
	// A project added while the relay runs, without a repo: its sync fails, and the relay says so.
	seq = w.srv.LastEvent()
	if _, err := w.srv.AddProject(t.Context(), gateway.Project{Name: "empty", Kind: "code"}); err != nil {
		t.Fatal(err)
	}
	ev, err = w.srv.WaitEvent(ctx, seq, func(e gateway.Event) bool { return e.Type == gateway.EventSynced && e.Project == "empty" })
	if err != nil || !strings.Contains(ev.Detail, "failed: the project has no repo") {
		t.Errorf("sync of a project without a repo = %+v, %v", ev, err)
	}
}

func TestAWrongSecret(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	bad := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(bad, []byte("not-the-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.cfg.SecretFile = bad
	w.startRelay()
	w.waitFor("the refusal in the log", func() bool { return strings.Contains(w.log.String(), "gateway: HTTP 401: unauthorized") })
}

func TestASampleIsNotPushed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if _, _, err := w.svc.Samples.Put("app", "fw.bin", "owner", strings.NewReader("secret firmware")); err != nil {
		t.Fatal(err)
	}
	w.startRelay()
	sid := w.save("agent/leak", "copy.bin", "secret firmware")
	w.waitPush("the refusal", sid, func(push string) bool { return strings.Contains(push, `"copy.bin" is a registered sample`) })
	if w.remoteTip("agent/leak") != "" {
		t.Error("the sample reached the remote")
	}
}

func TestAnotherBranchsUnitIsNotPushed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if _, _, err := w.svc.Samples.Put("app", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	w.startRelay()
	holder := w.mcp.Open("app", "?branch=agent/holder")
	w.mcp.OK("app", holder, "claim_unit", `{"unit":"sample:fw.bin"}`)
	w.mcp.OK("app", holder, "write", `{"path":"notes/c3bf47ea/names.jsonl","content":"{}"}`)
	w.saved(holder, "names")
	other := w.save("agent/other", "notes/c3bf47ea/mine.jsonl", "{}")
	w.waitPush("the refusal", other, func(push string) bool {
		return strings.Contains(push, `"notes/c3bf47ea/mine.jsonl" is in a unit that this branch does not hold`)
	})
	if w.remoteTip("agent/other") != "" {
		t.Error("the other branch reached the remote")
	}
	w.waitFor("the holder's push", func() bool { return w.remoteTip("agent/holder") != "" })
}

// A commit that changes another branch's unit is refused, though the session's next commit takes the change back and
// the branch's change is clean. The refusal names the commit.
func TestAnUndoneChangeToAnotherBranchsUnitIsNotPushed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if _, _, err := w.svc.Samples.Put("app", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	w.startRelay()
	holder := w.mcp.Open("app", "?branch=agent/holder")
	w.mcp.OK("app", holder, "claim_unit", `{"unit":"sample:fw.bin"}`)
	other := w.save("agent/other", "notes/c3bf47ea/mine.jsonl", "{}")
	bad := w.head(other)
	if err := os.Remove(filepath.Join(w.sessionDir(other), "work", "notes", "c3bf47ea", "mine.jsonl")); err != nil {
		t.Fatal(err)
	}
	w.mcp.OK("app", other, "write", `{"path":"ok.txt","content":"ok"}`)
	w.saved(other, "undo")

	w.waitPush("the refusal", other, func(push string) bool {
		return strings.Contains(push, `commit `+bad+`: "notes/c3bf47ea/mine.jsonl" is in a unit that this branch does not hold`)
	})
	if w.remoteTip("agent/other") != "" {
		t.Error("the branch reached the remote with the commit in its history")
	}
}
