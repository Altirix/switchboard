package workspace_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"

	"github.com/Altirix/switchboard/internal/cap/relay"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

var defaultSyncWait = workspace.SyncWait

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	// A test that fails must not wait five minutes for a push report in its cleanup.
	relay.PushWait = 2 * time.Second
	os.Exit(m.Run())
}

func TestSyncWaitDefault(t *testing.T) {
	t.Parallel()
	if defaultSyncWait != 20*time.Second {
		t.Errorf("SyncWait = %s", defaultSyncWait)
	}
}

const wait = 30 * time.Second

var git = gitx.Git{}

// remote makes a bare repository with one commit on main, as the project's "GitHub".
type env struct {
	log   *mcptest.LogBuffer
	t     *testing.T
	srv   *gateway.Server
	mcp   *mcptest.Client
	state string
}

// newEnv runs a gateway with the kind "code" (a git workspace) and the kind "notes" (a scratch workspace). The
// project "app" of kind code has repo as its remote.
// remote is a bare repository with a README on main.
func remote(t *testing.T) string {
	t.Helper()
	return gittest.Remote(t, map[string]string{"README": "hello\n"})
}

func newEnv(t *testing.T, repo string) *env {
	t.Helper()
	state := t.TempDir()
	srv, log := newServer(t, state)
	e := serve(t, srv, state, repo)
	e.log = log
	return e
}

// serve adds the project "app" of kind code to srv, with repo as its remote, and serves srv over HTTP.
func serve(t *testing.T, srv *gateway.Server, state, repo string) *env {
	t.Helper()
	if _, err := srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "code", Repo: repo}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return &env{t: t, srv: srv, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}, state: state}
}

// server is the MCP server of every test kind: this test binary.
var server = `"server":{"command":[` + quote(os.Args[0]) + `],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"`

// newServer makes a probed gateway on a state folder. A second server on the same folder is a gateway after a
// restart.
func newServer(t *testing.T, state string) (*gateway.Server, *mcptest.LogBuffer) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	log := &mcptest.LogBuffer{}
	return startServer(t, `"stateDir":`+quote(state)+`,"kinds":{
		"code":{"capabilities":["workspace"],"workspace":"git","projects":true,`+server+`},
		"notes":{"capabilities":["workspace"],`+server+`}}`, gateway.Options{
		Log:          slog.New(slog.NewTextHandler(log, nil)),
		Capabilities: map[string]gateway.Factory{workspace.Name: withProbe},
		NewID: func() string {
			mu.Lock()
			defer mu.Unlock()
			n++
			return fmt.Sprintf("S%dABCDEFG", n)
		},
	}), log
}

// startServer makes a probed gateway from the members of a config.
func startServer(t *testing.T, config string, opts gateway.Options) *gateway.Server {
	t.Helper()
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x",` + config + `}`))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	return srv
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (e *env) cache() string { return filepath.Join(e.state, "projects", "app", "cache.git") }

func (e *env) sessionDir(sid string) string {
	return filepath.Join(e.state, "projects", "app", "sessions", sid)
}

func (e *env) privateDir(sid string) string {
	return filepath.Join(e.state, "projects", "app", "private", sid)
}

// repo runs git in the session's clone, with its git directory outside the work tree.
func (e *env) repo(sid string, args ...string) string {
	e.t.Helper()
	g := git.Repo(filepath.Join(e.privateDir(sid), "git"), filepath.Join(e.sessionDir(sid), "work"))
	out, err := g.Run(context.Background(), e.state, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// show reads a file of a branch in the cache.
func (e *env) show(branch, file string) string {
	e.t.Helper()
	return gittest.Run(e.t, e.cache(), "show", "refs/heads/"+branch+":"+file)
}

func TestDefaultBranchSaveAndWIP(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	branch := "agent/tester-bot-" + strings.ToLower(sid[:6])
	if out, isErr := e.mcp.Call("app", sid, "workspace_save", `{"message":"x"}`); !isErr || !strings.Contains(out, "does not exist yet") {
		t.Errorf("save before bind = %q", out)
	}
	e.mcp.OK("app", sid, "write", `{"path":"a.txt","content":"one"}`)
	work := filepath.Join(e.sessionDir(sid), "work")
	if b, err := fs.ReadFile(os.DirFS(work), "README"); err != nil || string(b) != "hello\n" {
		t.Errorf("the clone must hold main: %q, %v", b, err)
	}
	e.checkClone(sid, branch)
	if out := e.mcp.OK("app", sid, "workspace_save", `{"message":"add a"}`); !strings.Contains(out, "Saved") || !strings.Contains(out, branch) {
		t.Errorf("save = %q", out)
	}
	if got := e.show(branch, "a.txt"); got != "one" {
		t.Errorf("a.txt = %q", got)
	}
	msg := gittest.Run(t, e.cache(), "log", "-1", "--format=%an%n%B", "refs/heads/"+branch)
	if !strings.Contains(msg, "switchboard\nadd a\n\nSwitchboard-Session: "+sid+"\nSwitchboard-Client: Tester Bot") {
		t.Errorf("commit = %q", msg)
	}
	if out := e.mcp.OK("app", sid, "workspace_save", `{"message":"again"}`); !strings.Contains(out, "Nothing changed") {
		t.Errorf("second save = %q", out)
	}
	if out, isErr := e.mcp.Call("app", sid, "workspace_save", `{"message":"  "}`); !isErr || !strings.Contains(out, "empty") {
		t.Errorf("empty message = %q", out)
	}
	if out, isErr := e.mcp.Call("app", sid, "workspace_save", `[]`); !isErr {
		t.Errorf("bad arguments = %q", out)
	}
	e.checkStatus(sid, branch)
	e.mcp.OK("app", sid, "write", `{"path":"b.txt","content":"two"}`)
	e.mcp.End("app", sid)
	if got := e.show(branch, "b.txt"); got != "two" {
		t.Errorf("WIP b.txt = %q", got)
	}
	if msg := gittest.Run(t, e.cache(), "log", "-1", "--format=%s", "refs/heads/"+branch); msg != "WIP: session "+sid+" (client delete)" {
		t.Errorf("WIP subject = %q", msg)
	}
	for _, d := range []string{e.sessionDir(sid), e.privateDir(sid)} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s must go: %v", d, err)
		}
	}
	e.checkUpdates(sid, branch)
}

// checkClone checks the session's clone: no .git in the work tree, no remote, no gc, and HEAD on the branch.
func (e *env) checkClone(sid, branch string) {
	e.t.Helper()
	if _, err := os.Lstat(filepath.Join(e.sessionDir(sid), "work", ".git")); !os.IsNotExist(err) {
		e.t.Errorf("the work tree must have no .git: %v", err)
	}
	if got := e.repo(sid, "remote"); got != "" {
		e.t.Errorf("the clone must have no remote: %q", got)
	}
	if got := e.repo(sid, "config", "gc.auto"); got != "0" {
		e.t.Errorf("gc.auto = %q", got)
	}
	if got := e.repo(sid, "symbolic-ref", "HEAD"); got != "refs/heads/"+branch {
		e.t.Errorf("HEAD = %q", got)
	}
}

func (e *env) checkStatus(sid, branch string) {
	e.t.Helper()
	ws := e.mcp.Status("app", sid, "workspace")
	if ws["mode"] != "git" || ws["branch"] != branch || ws["base"] != "main" || ws["derived"] != false || ws["published"] == "" {
		e.t.Errorf("status = %v", ws)
	}
}

// checkUpdates wants two branch_updated events: the save and the WIP commit.
func (e *env) checkUpdates(sid, branch string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var updates []gateway.Event
	for _, ev := range e.srv.EventsSince(ctx, 0) {
		if ev.Type == gateway.EventBranchUpdated {
			updates = append(updates, ev)
		}
	}
	if len(updates) != 2 || updates[0].Branch != branch || updates[0].Session != sid || updates[0].Project != "app" || len(updates[1].Commit) != 40 {
		e.t.Errorf("branch events = %+v", updates)
	}
}

func TestCheckoutBeforeBind(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	for args, want := range map[string]string{
		`{"branch":"main"}`:                                "only branches that start with",
		`{"branch":"agent/x"}`:                             "does not exist; set create",
		`{"branch":"agent/x..y","create":true}`:            "not a valid branch name",
		`{"branch":""}`:                                    "not a valid branch name",
		`{"branch":"agent/x","create":true,"base":"nope"}`: "base \"nope\" does not exist",
		`{"branch":"agent/x","create":true,"base":"a..b"}`: "base \"a..b\" is not a valid",
		`{"branch":"nope","readonly":true}`:                "does not exist, so it cannot be read",
		`[]`:                                               "arguments",
	} {
		if out, isErr := e.mcp.Call("app", sid, "workspace_checkout", args); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s = %q, want %q", args, out, want)
		}
	}
	if out := e.mcp.OK("app", sid, "workspace_checkout", `{"branch":"agent/feature","create":true,"base":"main"}`); !strings.Contains(out, "agent/feature") {
		t.Errorf("checkout = %q", out)
	}
	if ws := e.mcp.Status("app", sid, "workspace"); ws["branch"] != "agent/feature" || ws["bound"] != false {
		t.Errorf("status before bind = %v", ws)
	}
	e.mcp.OK("app", sid, "write", `{"path":"f.txt","content":"f"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"f"}`)
	if got := e.show("agent/feature", "f.txt"); got != "f" {
		t.Errorf("f.txt = %q", got)
	}
	if out, isErr := e.mcp.Call("app", sid, "workspace_checkout", `{"branch":"agent/other","create":true}`); !isErr || !strings.Contains(out, "already works on branch \"agent/feature\"") {
		t.Errorf("checkout after bind = %q", out)
	}
	e.mcp.End("app", sid)
	// The branch exists now: a new session continues it, and base has no use.
	sid2 := e.mcp.Open("app", "")
	if out, isErr := e.mcp.Call("app", sid2, "workspace_checkout", `{"branch":"agent/feature","base":"main"}`); !isErr || !strings.Contains(out, "base has no use") {
		t.Errorf("base on an existing branch = %q", out)
	}
	e.mcp.OK("app", sid2, "workspace_checkout", `{"branch":"agent/feature"}`)
	if _, err := os.Stat(filepath.Join(e.sessionDir(sid2), "work", "f.txt")); err == nil {
		t.Error("no clone before bind")
	}
	e.mcp.OK("app", sid2, "whoami", `{}`)
	if b, err := os.ReadFile(filepath.Join(e.sessionDir(sid2), "work", "f.txt")); err != nil || string(b) != "f" {
		t.Errorf("the second session must start from the saved branch: %q, %v", b, err)
	}
}

func TestBranchFromTheAddress(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	status, _, msgs := e.mcp.Post("app", "?branch=main", "", mcptest.InitBody)
	if status != http.StatusBadRequest || len(msgs) != 1 || msgs[0].Error == nil || msgs[0].Error.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("?branch=main: %d %+v", status, msgs)
	}
	sid := e.mcp.Open("app", "?branch=agent/from-url")
	e.mcp.OK("app", sid, "write", `{"path":"u.txt","content":"u"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"u"}`)
	if got := e.show("agent/from-url", "u.txt"); got != "u" {
		t.Errorf("u.txt = %q", got)
	}
}

func TestOneWriterPerBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	a := e.mcp.Open("app", "?branch=agent/shared")
	e.mcp.OK("app", a, "write", `{"path":"a.txt","content":"a"}`)
	e.mcp.OK("app", a, "workspace_save", `{"message":"a"}`)
	b := e.mcp.Open("app", "?branch=agent/shared")
	e.mcp.OK("app", b, "whoami", `{}`)
	ws := e.mcp.Status("app", b, "workspace")
	derived := "agent/shared+" + strings.ToLower(b[:6])
	if ws["branch"] != derived || ws["derived"] != true || ws["base"] != "agent/shared" {
		t.Errorf("second writer = %v", ws)
	}
	if got, err := os.ReadFile(filepath.Join(e.sessionDir(b), "work", "a.txt")); err != nil || string(got) != "a" {
		t.Errorf("the derived branch must start from the first writer's save: %q, %v", got, err)
	}
	e.mcp.OK("app", b, "write", `{"path":"b.txt","content":"b"}`)
	e.mcp.End("app", b)
	if got := e.show(derived, "b.txt"); got != "b" {
		t.Errorf("derived b.txt = %q", got)
	}
	// The end of the second session does not free the first session's lease.
	b2 := e.mcp.Open("app", "?branch=agent/shared")
	e.mcp.OK("app", b2, "whoami", `{}`)
	if ws := e.mcp.Status("app", b2, "workspace"); ws["derived"] != true {
		t.Errorf("a third writer while the first lives = %v", ws)
	}
	e.mcp.End("app", b2)
	e.mcp.End("app", a)
	// The lease is free again: a third session writes the branch itself.
	c := e.mcp.Open("app", "?branch=agent/shared")
	e.mcp.OK("app", c, "whoami", `{}`)
	if ws := e.mcp.Status("app", c, "workspace"); ws["branch"] != "agent/shared" || ws["derived"] != false {
		t.Errorf("after the writer ended = %v", ws)
	}
}

func TestReadOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	if out := e.mcp.OK("app", sid, "workspace_checkout", `{"branch":"main","readonly":true}`); !strings.Contains(out, "cannot save") {
		t.Errorf("checkout = %q", out)
	}
	e.mcp.OK("app", sid, "write", `{"path":"r.txt","content":"r"}`)
	if out, isErr := e.mcp.Call("app", sid, "workspace_save", `{"message":"r"}`); !isErr || !strings.Contains(out, "cannot save") {
		t.Errorf("save = %q", out)
	}
	if ws := e.mcp.Status("app", sid, "workspace"); ws["readOnly"] != true || ws["branch"] != "main" {
		t.Errorf("status = %v", ws)
	}
	before := gittest.Run(t, e.cache(), "for-each-ref", "--format=%(refname) %(objectname)")
	e.mcp.End("app", sid)
	if after := gittest.Run(t, e.cache(), "for-each-ref", "--format=%(refname) %(objectname)"); after != before {
		t.Errorf("a read-only session changed the cache:\n%s\n%s", before, after)
	}
	if _, err := os.Stat(e.sessionDir(sid)); !os.IsNotExist(err) {
		t.Errorf("the session directory must go: %v", err)
	}
}

func TestEmptyRepository(t *testing.T) {
	t.Parallel()
	bare := filepath.Join(t.TempDir(), "empty.git")
	gittest.Run(t, filepath.Dir(bare), "init", "--quiet", "--bare", bare)
	e := newEnv(t, bare)
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	if out := e.mcp.OK("app", sid, "workspace_save", `{"message":"nothing"}`); !strings.HasSuffix(out, "at (no commit).") {
		t.Errorf("save of nothing = %q", out)
	}
	e.mcp.OK("app", sid, "write", `{"path":"first.txt","content":"1"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"root"}`)
	branch := "agent/tester-bot-" + strings.ToLower(sid[:6])
	if got := e.show(branch, "first.txt"); got != "1" {
		t.Errorf("first.txt = %q", got)
	}
	// A session that saves nothing leaves no branch.
	sid2 := e.mcp.Open("app", "")
	e.mcp.OK("app", sid2, "whoami", `{}`)
	e.mcp.End("app", sid2)
	if out := gittest.Run(t, e.cache(), "for-each-ref", "--format=%(refname)"); strings.Count(out, "refs/heads/") != 1 {
		t.Errorf("refs = %q", out)
	}
}

func TestEndParksWhenThePublishFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "?branch=agent/park")
	e.mcp.OK("app", sid, "write", `{"path":"p.txt","content":"p"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"p"}`)
	// Someone else moves the branch in the cache: the session's next publish is not a fast-forward.
	main := gittest.Run(t, e.cache(), "rev-parse", "refs/heads/main")
	other := gittest.Run(t, e.cache(), "commit-tree", "-p", main, "-m", "other", main+"^{tree}")
	gittest.Run(t, e.cache(), "update-ref", "refs/heads/agent/park", other)
	e.mcp.OK("app", sid, "write", `{"path":"q.txt","content":"q"}`)
	if out, isErr := e.mcp.Call("app", sid, "workspace_save", `{"message":"q"}`); !isErr || !strings.Contains(out, "does not have") {
		t.Errorf("save = %q", out)
	}
	e.mcp.End("app", sid)
	if _, err := os.Stat(filepath.Join(e.sessionDir(sid), "work", "q.txt")); err != nil {
		t.Errorf("a parked session keeps its directory: %v", err)
	}
}

func TestScratch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "")
	status, _, msgs := e.mcp.Post("notes", "?branch=agent/x", "", mcptest.InitBody)
	if status != http.StatusBadRequest || len(msgs) != 1 || !strings.Contains(msgs[0].Error.Message, "no git workspace") {
		t.Errorf("?branch= on scratch: %d %+v", status, msgs)
	}
	sid := e.mcp.Open("notes", "")
	if out, isErr := e.mcp.Call("notes", sid, "workspace_save", `{"message":"x"}`); !isErr || !strings.Contains(out, "no tool") {
		t.Errorf("a scratch kind has no workspace_save: %q", out)
	}
	e.mcp.OK("notes", sid, "write", `{"path":"n.txt","content":"n"}`)
	if ws := e.mcp.Status("notes", sid, "workspace"); ws["mode"] != "scratch" {
		t.Errorf("status = %v", ws)
	}
	dir := filepath.Join(e.state, "projects", "notes", "sessions", sid)
	if _, err := os.Stat(filepath.Join(dir, "work", "n.txt")); err != nil {
		t.Fatal(err)
	}
	e.mcp.End("notes", sid)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("a scratch directory must go: %v", err)
	}
}

func TestDirectFetchFailureIsNotFatal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, filepath.Join(t.TempDir(), "missing.git"))
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "write", `{"path":"x.txt","content":"x"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"x"}`)
	if !strings.Contains(e.log.String(), "cannot fetch") {
		t.Errorf("log = %s", e.log.String())
	}
}

func TestNoRepoNoFetch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	if strings.Contains(e.log.String(), "cannot fetch") {
		t.Errorf("a project without a repo must not fetch: %s", e.log.String())
	}
}

func TestSlug(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Claude Code":                 "claude-code",
		"  --x--  ":                   "x",
		"":                            "agent",
		"日本":                          "agent",
		"a/b..c":                      "a-b-c",
		strings.Repeat("abc", 20):     "abcabcabcabcabcabcabcabc",
		"abcdefghijklmnopqrstuvw-xyz": "abcdefghijklmnopqrstuvw",
		"`a{z/0:9@Z":                  "a-z-0-9-z", // the characters next to the ranges
	} {
		if got := workspace.Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
	for id, want := range map[string]string{"ABCDEFGHIJ": "agent/x-abcdef", "ABCDEF": "agent/x-abcdef", "AB": "agent/x-ab"} {
		if got := workspace.DefaultBranch("X", id); got != want {
			t.Errorf("DefaultBranch(X, %q) = %q, want %q", id, got, want)
		}
	}
}

func TestEnsureCache(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cache, err := workspace.EnsureCache(context.Background(), git, dir)
	if err != nil || cache != filepath.Join(dir, "cache.git") {
		t.Fatalf("EnsureCache = %q, %v", cache, err)
	}
}

// probed adds the tool "probe" to the workspace capability. It shows what Branch and Save give to other capabilities.
type probed struct{ *workspace.Capability }

func withProbe(env gateway.CapabilityEnv) (gateway.Capability, error) {
	c, err := workspace.New(env)
	return probed{c.(*workspace.Capability)}, err
}

func (p probed) Tools() []gateway.Tool {
	return append(p.Capability.Tools(), gateway.Tool{
		Definition: json.RawMessage(`{"name":"probe","inputSchema":{"type":"object"}}`),
		Call: func(ctx context.Context, s *gateway.Session, _ json.RawMessage) (string, error) {
			branch, writable := workspace.Branch(s)
			commit, changed, err := workspace.Save(ctx, s, "probe")
			return fmt.Sprintf("%s %v %d %v %v", branch, writable, len(commit), changed, err), nil
		},
	})
}

func TestBranchAndSaveForOtherCapabilities(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	if got := e.mcp.OK("app", sid, "probe", `{}`); got != " false 0 false "+workspace.ErrNoClone.Error() {
		t.Errorf("before bind = %q", got)
	}
	e.mcp.OK("app", sid, "write", `{"path":"p.txt","content":"p"}`)
	got := e.mcp.OK("app", sid, "probe", `{}`)
	if !strings.HasPrefix(got, "agent/") || !strings.HasSuffix(got, " true 40 true <nil>") {
		t.Errorf("after a change = %q", got)
	}
	if got := e.mcp.OK("app", sid, "probe", `{}`); !strings.HasSuffix(got, " true 40 false <nil>") {
		t.Errorf("with nothing new = %q", got)
	}
	ro := e.mcp.Open("app", "")
	e.mcp.OK("app", ro, "workspace_checkout", `{"branch":"main","readonly":true}`)
	e.mcp.OK("app", ro, "whoami", `{}`)
	if got := e.mcp.OK("app", ro, "probe", `{}`); got != "main false 0 false "+workspace.ErrNoClone.Error() {
		t.Errorf("read-only = %q", got)
	}
}

func TestRecoverPushesTheOrphansWork(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "?branch=agent/crash")
	e.mcp.OK("app", sid, "write", `{"path":"c.txt","content":"c"}`)
	// A second gateway on the same folder sees the session as an orphan, as after a crash.
	after, _ := newServer(t, e.state)
	if n, err := after.Recover(); n != 1 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ev, err := after.WaitEvent(ctx, 0, func(ev gateway.Event) bool { return ev.Type == gateway.EventSessionEnd })
	if err != nil || ev.Detail != "ended: orphaned" {
		t.Fatalf("end = %+v, %v", ev, err)
	}
	if got := e.show("agent/crash", "c.txt"); got != "c" {
		t.Errorf("WIP c.txt = %q", got)
	}
}

func TestRecoverWithoutStateParks(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "?branch=agent/lost")
	e.mcp.OK("app", sid, "whoami", `{}`)
	if err := os.WriteFile(filepath.Join(e.privateDir(sid), "workspace.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	after, _ := newServer(t, e.state)
	if n, err := after.Recover(); n != 0 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if got := after.Sessions("app"); len(got) != 1 || got[0].State != gateway.StateParked || !strings.Contains(got[0].Error, "names no branch") {
		t.Errorf("sessions = %+v", got)
	}
	if err := os.Remove(filepath.Join(e.privateDir(sid), "workspace.json")); err != nil {
		t.Fatal(err)
	}
	// The gateway's own record of the parked session goes too, so that the next start recovers it again.
	parked := state.Coll[json.RawMessage]("parked")
	if err := after.State().Update(t.Context(), func(tx *state.Tx) error { return parked.Delete(tx, sid) }); err != nil {
		t.Fatal(err)
	}
	again, _ := newServer(t, e.state)
	if _, err := again.Recover(); err != nil {
		t.Fatal(err)
	}
	if got := again.Sessions("app"); len(got) != 1 || !strings.Contains(got[0].Error, "workspace.json") {
		t.Errorf("sessions without the file = %+v", got)
	}
}

// relayEnv runs a gateway whose kind "app" uses the relay, so the workspace asks the relay to sync. No relay runs:
// the test writes the reports.
func relayEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("a-secret-of-thirty-two-characters"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	log := &mcptest.LogBuffer{}
	st := gatewaytest.State(t, state)
	book := relay.NewBook(st)
	srv := startServer(t, `"stateDir":`+quote(state)+`,"relay":{"listen":"y","secretFile":`+quote(secret)+`},
		"kinds":{"code":{"capabilities":["relay","workspace"],"workspace":"git","projects":true,`+server+`}}`,
		gateway.Options{Log: slog.New(slog.NewTextHandler(log, nil)), State: st, Relay: book, Capabilities: map[string]gateway.Factory{workspace.Name: workspace.New, relay.Name: relay.New(book)}})
	e := serve(t, srv, state, "")
	e.log = log
	return e
}

// lastCommand gives the ID of the newest command in the outbox, or 0.
func lastCommand(t *testing.T, srv *gateway.Server) int64 {
	t.Helper()
	var last int64
	err := srv.State().View(t.Context(), func(tx *state.Tx) error {
		cmds, err := tx.Outbox(0)
		if n := len(cmds); n > 0 {
			last = cmds[n-1].ID
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return last
}

// nextSync waits for the first sync command after the ID after.
func nextSync(ctx context.Context, srv *gateway.Server, after int64) (state.Command, error) {
	for ctx.Err() == nil {
		cmds, err := srv.State().WaitOutbox(ctx, after)
		if err != nil {
			return state.Command{}, err
		}
		for _, c := range cmds {
			if c.Type == relayapi.CommandSync {
				return c, nil
			}
			after = c.ID
		}
	}
	return state.Command{}, ctx.Err()
}

// synced gives the gateway the relay's report of a sync that answers the command with the ID command, or 0.
func (e *env) synced(commit string, command int64) {
	_ = e.srv.Report(context.Background(), relayapi.Report{Type: relayapi.ReportSynced, Project: "app", Commit: commit, Command: command})
}

// A new session waits for the report that answers its own sync request. A late report for an earlier request may
// come from a fetch that started before the remote moved, so the session must not start from it.
//
// Not parallel: it changes workspace.SyncWait, and parallel tests start only after it ends.
func TestASessionWaitsForTheAnswerToItsRequest(t *testing.T) { //nolint:paralleltest // See above.
	old := workspace.SyncWait
	workspace.SyncWait = 10 * time.Second
	defer func() { workspace.SyncWait = old }()
	e := relayEnv(t)
	const delay = 300 * time.Millisecond
	seq := lastCommand(t, e.srv)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := nextSync(ctx, e.srv, seq)
		if err != nil {
			return
		}
		// Two reports that do not answer this request: a timed sync, and the answer to an earlier request.
		e.synced("old", 0)
		e.synced("old", req.ID-1)
		t := time.NewTimer(delay)
		defer t.Stop()
		<-t.C
		e.synced("new", req.ID)
	}()
	begin := time.Now()
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	if got := time.Since(begin); got < delay || got >= workspace.SyncWait {
		t.Errorf("the session started after %s; it must wait for its own answer, %s", got, delay)
	}
	if strings.Contains(e.log.String(), "did not sync") {
		t.Errorf("an answered request is logged as not answered: %s", e.log.String())
	}
}

// A session that waits for the relay's sync does not hold the cache lock, so another session can save.
//
// Not parallel: it changes workspace.SyncWait.
func TestAWaitForTheRelayDoesNotStopASave(t *testing.T) { //nolint:paralleltest // See above.
	old := workspace.SyncWait
	workspace.SyncWait = time.Minute
	defer func() { workspace.SyncWait = old }()
	e := relayEnv(t)
	// The saver asks twice: at the address with ?branch= and at bind.
	answer := func(seq int64) {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		for range 2 {
			req, err := nextSync(ctx, e.srv, seq)
			if err != nil {
				return
			}
			e.synced("", req.ID)
			seq = req.ID
		}
	}
	seq := lastCommand(t, e.srv)
	go answer(seq)
	saver := e.mcp.Open("app", "?branch=agent/saver")
	e.mcp.OK("app", saver, "write", `{"path":"a.txt","content":"a"}`)
	seq = lastCommand(t, e.srv)
	waiter := e.mcp.Open("app", "")
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.mcp.Call("app", waiter, "workspace_checkout", `{"branch":"agent/waiter","create":true}`)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	req, err := nextSync(ctx, e.srv, seq)
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	e.mcp.OK("app", saver, "workspace_save", `{"message":"a"}`)
	if got := time.Since(begin); got >= workspace.SyncWait/2 {
		t.Errorf("the save waited %s for the other session's sync", got)
	}
	e.synced("", req.ID)
	<-done
	// The end path of the saver waits for the relay's report on its commit.
	commit, _ := e.mcp.Status("app", saver, "workspace")["published"].(string)
	if err := e.srv.Report(ctx, relayapi.Report{Type: relayapi.ReportPushed, Project: "app", Branch: "agent/saver", Commit: commit}); err != nil {
		t.Error(err)
	}
}
