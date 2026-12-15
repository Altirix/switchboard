package workspace_test

import (
	"bytes"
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

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

const wait = 30 * time.Second

var git = gitx.Git{}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git.Run(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// remote makes a bare repository with one commit on main, as the project's "GitHub".
func remote(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bare := filepath.Join(dir, "remote.git")
	seed := filepath.Join(dir, "seed")
	run(t, dir, "init", "--quiet", "--bare", bare)
	run(t, dir, "init", "--quiet", seed)
	if err := os.WriteFile(filepath.Join(seed, "README"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, seed, "add", "README")
	run(t, seed, "commit", "--quiet", "-m", "first")
	run(t, seed, "push", "--quiet", bare, "HEAD:refs/heads/main")
	return bare
}

// logBuffer is a log destination that many goroutines may write.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type env struct {
	log   *logBuffer
	t     *testing.T
	srv   *gateway.Server
	http  *httptest.Server
	state string
}

// newEnv runs a gateway with the kind "code" (a git workspace) and the kind "notes" (a scratch workspace). The
// project "app" of kind code has repo as its remote.
func newEnv(t *testing.T, repo string) *env {
	t.Helper()
	state := t.TempDir()
	server := `"server":{"command":[` + quote(os.Args[0]) + `],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"`
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":` + quote(state) + `,"kinds":{
		"code":{"capabilities":["workspace"],"workspace":"git","projects":true,` + server + `},
		"notes":{"capabilities":["workspace"],` + server + `}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	n := 0
	log := &logBuffer{}
	srv, err := gateway.New(cfg, gateway.Options{
		Log:          slog.New(slog.NewTextHandler(log, nil)),
		Capabilities: map[string]gateway.Factory{workspace.Name: workspace.New},
		NewID: func() string {
			mu.Lock()
			defer mu.Unlock()
			n++
			return fmt.Sprintf("S%dABCDEFG", n)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddProject(gateway.Project{Name: "app", Kind: "code", Repo: repo}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	return &env{t: t, srv: srv, http: ts, state: state, log: log}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (e *env) post(path, sid, body string) (int, http.Header, []jsonrpc.Message) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.http.URL+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		req.Header.Set(gateway.HeaderSession, sid)
	}
	resp, err := e.http.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	msgs, _, _ := jsonrpc.Parse(buf.Bytes())
	return resp.StatusCode, resp.Header, msgs
}

const initBody = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"Tester Bot","version":"1"}}}`

// open starts a session of a project. query is added to the address, such as "?branch=agent/x".
func (e *env) open(project, query string) string {
	e.t.Helper()
	status, h, msgs := e.post("/"+project+"/mcp"+query, "", initBody)
	if status != http.StatusOK || h.Get(gateway.HeaderSession) == "" {
		e.t.Fatalf("initialize: %d %+v", status, msgs)
	}
	return h.Get(gateway.HeaderSession)
}

// call runs a tool and gives its text and whether it is an error.
func (e *env) call(project, sid, tool, args string) (string, bool) {
	e.t.Helper()
	_, _, msgs := e.post("/"+project+"/mcp", sid, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`)
	if len(msgs) != 1 {
		e.t.Fatalf("%s: %d replies", tool, len(msgs))
	}
	if msgs[0].Error != nil {
		return msgs[0].Error.Message, true
	}
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(msgs[0].Result, &r); err != nil || len(r.Content) == 0 {
		e.t.Fatalf("%s: result %s", tool, msgs[0].Result)
	}
	return r.Content[0].Text, r.IsError
}

func (e *env) ok(project, sid, tool, args string) string {
	e.t.Helper()
	out, isErr := e.call(project, sid, tool, args)
	if isErr {
		e.t.Fatalf("%s %s: %s", tool, args, out)
	}
	return out
}

func (e *env) end(project, sid string) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, e.http.URL+"/"+project+"/mcp", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set(gateway.HeaderSession, sid)
	resp, err := e.http.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func (e *env) cache() string { return filepath.Join(e.state, "projects", "app", "cache.git") }

func (e *env) sessionDir(sid string) string {
	return filepath.Join(e.state, "projects", "app", "sessions", sid)
}

// show reads a file of a branch in the cache.
func (e *env) show(branch, file string) string {
	e.t.Helper()
	return run(e.t, e.cache(), "show", "refs/heads/"+branch+":"+file)
}

func (e *env) status(project, sid string) map[string]any {
	e.t.Helper()
	var st gateway.Status
	if err := json.Unmarshal([]byte(e.ok(project, sid, "workspace_status", `{}`)), &st); err != nil {
		e.t.Fatal(err)
	}
	ws, _ := st.Capabilities["workspace"].(map[string]any)
	return ws
}

func TestDefaultBranchSaveAndWIP(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.open("app", "")
	branch := "agent/tester-bot-" + strings.ToLower(sid[:6])
	if out, isErr := e.call("app", sid, "workspace_save", `{"message":"x"}`); !isErr || !strings.Contains(out, "does not exist yet") {
		t.Errorf("save before bind = %q", out)
	}
	e.ok("app", sid, "write", `{"path":"a.txt","content":"one"}`)
	work := filepath.Join(e.sessionDir(sid), "work")
	if b, err := fs.ReadFile(os.DirFS(work), "README"); err != nil || string(b) != "hello\n" {
		t.Errorf("the clone must hold main: %q, %v", b, err)
	}
	if got := run(t, work, "remote"); got != "" {
		t.Errorf("the clone must have no remote: %q", got)
	}
	if got := run(t, work, "config", "gc.auto"); got != "0" {
		t.Errorf("gc.auto = %q", got)
	}
	if got := run(t, work, "symbolic-ref", "HEAD"); got != "refs/heads/"+branch {
		t.Errorf("HEAD = %q", got)
	}
	if out := e.ok("app", sid, "workspace_save", `{"message":"add a"}`); !strings.Contains(out, "Saved") || !strings.Contains(out, branch) {
		t.Errorf("save = %q", out)
	}
	if got := e.show(branch, "a.txt"); got != "one" {
		t.Errorf("a.txt = %q", got)
	}
	msg := run(t, e.cache(), "log", "-1", "--format=%an%n%B", "refs/heads/"+branch)
	if !strings.Contains(msg, "switchboard\nadd a\n\nSwitchboard-Session: "+sid+"\nSwitchboard-Client: Tester Bot") {
		t.Errorf("commit = %q", msg)
	}
	if out := e.ok("app", sid, "workspace_save", `{"message":"again"}`); !strings.Contains(out, "Nothing changed") {
		t.Errorf("second save = %q", out)
	}
	if out, isErr := e.call("app", sid, "workspace_save", `{"message":"  "}`); !isErr || !strings.Contains(out, "empty") {
		t.Errorf("empty message = %q", out)
	}
	if out, isErr := e.call("app", sid, "workspace_save", `[]`); !isErr {
		t.Errorf("bad arguments = %q", out)
	}
	e.checkStatus(sid, branch)
	e.ok("app", sid, "write", `{"path":"b.txt","content":"two"}`)
	e.end("app", sid)
	if got := e.show(branch, "b.txt"); got != "two" {
		t.Errorf("WIP b.txt = %q", got)
	}
	if msg := run(t, e.cache(), "log", "-1", "--format=%s", "refs/heads/"+branch); msg != "WIP: session "+sid+" (client delete)" {
		t.Errorf("WIP subject = %q", msg)
	}
	if _, err := os.Stat(e.sessionDir(sid)); !os.IsNotExist(err) {
		t.Errorf("the session directory must go: %v", err)
	}
	e.checkUpdates(sid, branch)
}

func (e *env) checkStatus(sid, branch string) {
	e.t.Helper()
	ws := e.status("app", sid)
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
	sid := e.open("app", "")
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
		if out, isErr := e.call("app", sid, "workspace_checkout", args); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s = %q, want %q", args, out, want)
		}
	}
	if out := e.ok("app", sid, "workspace_checkout", `{"branch":"agent/feature","create":true,"base":"main"}`); !strings.Contains(out, "agent/feature") {
		t.Errorf("checkout = %q", out)
	}
	if ws := e.status("app", sid); ws["branch"] != "agent/feature" || ws["bound"] != false {
		t.Errorf("status before bind = %v", ws)
	}
	e.ok("app", sid, "write", `{"path":"f.txt","content":"f"}`)
	e.ok("app", sid, "workspace_save", `{"message":"f"}`)
	if got := e.show("agent/feature", "f.txt"); got != "f" {
		t.Errorf("f.txt = %q", got)
	}
	if out, isErr := e.call("app", sid, "workspace_checkout", `{"branch":"agent/other","create":true}`); !isErr || !strings.Contains(out, "already works on branch \"agent/feature\"") {
		t.Errorf("checkout after bind = %q", out)
	}
	e.end("app", sid)
	// The branch exists now: a new session continues it, and base has no use.
	sid2 := e.open("app", "")
	if out, isErr := e.call("app", sid2, "workspace_checkout", `{"branch":"agent/feature","base":"main"}`); !isErr || !strings.Contains(out, "base has no use") {
		t.Errorf("base on an existing branch = %q", out)
	}
	e.ok("app", sid2, "workspace_checkout", `{"branch":"agent/feature"}`)
	if _, err := os.Stat(filepath.Join(e.sessionDir(sid2), "work", "f.txt")); err == nil {
		t.Error("no clone before bind")
	}
	e.ok("app", sid2, "whoami", `{}`)
	if b, err := os.ReadFile(filepath.Join(e.sessionDir(sid2), "work", "f.txt")); err != nil || string(b) != "f" {
		t.Errorf("the second session must start from the saved branch: %q, %v", b, err)
	}
}

func TestBranchFromTheAddress(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	status, _, msgs := e.post("/app/mcp?branch=main", "", initBody)
	if status != http.StatusBadRequest || len(msgs) != 1 || msgs[0].Error == nil || msgs[0].Error.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("?branch=main: %d %+v", status, msgs)
	}
	sid := e.open("app", "?branch=agent/from-url")
	e.ok("app", sid, "write", `{"path":"u.txt","content":"u"}`)
	e.ok("app", sid, "workspace_save", `{"message":"u"}`)
	if got := e.show("agent/from-url", "u.txt"); got != "u" {
		t.Errorf("u.txt = %q", got)
	}
}

func TestOneWriterPerBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	a := e.open("app", "?branch=agent/shared")
	e.ok("app", a, "write", `{"path":"a.txt","content":"a"}`)
	e.ok("app", a, "workspace_save", `{"message":"a"}`)
	b := e.open("app", "?branch=agent/shared")
	e.ok("app", b, "whoami", `{}`)
	ws := e.status("app", b)
	derived := "agent/shared+" + strings.ToLower(b[:6])
	if ws["branch"] != derived || ws["derived"] != true || ws["base"] != "agent/shared" {
		t.Errorf("second writer = %v", ws)
	}
	if got, err := os.ReadFile(filepath.Join(e.sessionDir(b), "work", "a.txt")); err != nil || string(got) != "a" {
		t.Errorf("the derived branch must start from the first writer's save: %q, %v", got, err)
	}
	e.ok("app", b, "write", `{"path":"b.txt","content":"b"}`)
	e.end("app", b)
	if got := e.show(derived, "b.txt"); got != "b" {
		t.Errorf("derived b.txt = %q", got)
	}
	// The end of the second session does not free the first session's lease.
	b2 := e.open("app", "?branch=agent/shared")
	e.ok("app", b2, "whoami", `{}`)
	if ws := e.status("app", b2); ws["derived"] != true {
		t.Errorf("a third writer while the first lives = %v", ws)
	}
	e.end("app", b2)
	e.end("app", a)
	// The lease is free again: a third session writes the branch itself.
	c := e.open("app", "?branch=agent/shared")
	e.ok("app", c, "whoami", `{}`)
	if ws := e.status("app", c); ws["branch"] != "agent/shared" || ws["derived"] != false {
		t.Errorf("after the writer ended = %v", ws)
	}
}

func TestReadOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.open("app", "")
	if out := e.ok("app", sid, "workspace_checkout", `{"branch":"main","readonly":true}`); !strings.Contains(out, "cannot save") {
		t.Errorf("checkout = %q", out)
	}
	e.ok("app", sid, "write", `{"path":"r.txt","content":"r"}`)
	if out, isErr := e.call("app", sid, "workspace_save", `{"message":"r"}`); !isErr || !strings.Contains(out, "cannot save") {
		t.Errorf("save = %q", out)
	}
	if ws := e.status("app", sid); ws["readOnly"] != true || ws["branch"] != "main" {
		t.Errorf("status = %v", ws)
	}
	before := run(t, e.cache(), "for-each-ref", "--format=%(refname) %(objectname)")
	e.end("app", sid)
	if after := run(t, e.cache(), "for-each-ref", "--format=%(refname) %(objectname)"); after != before {
		t.Errorf("a read-only session changed the cache:\n%s\n%s", before, after)
	}
	if _, err := os.Stat(e.sessionDir(sid)); !os.IsNotExist(err) {
		t.Errorf("the session directory must go: %v", err)
	}
}

func TestEmptyRepository(t *testing.T) {
	t.Parallel()
	bare := filepath.Join(t.TempDir(), "empty.git")
	run(t, filepath.Dir(bare), "init", "--quiet", "--bare", bare)
	e := newEnv(t, bare)
	sid := e.open("app", "")
	e.ok("app", sid, "whoami", `{}`)
	if out := e.ok("app", sid, "workspace_save", `{"message":"nothing"}`); !strings.HasSuffix(out, "at (no commit).") {
		t.Errorf("save of nothing = %q", out)
	}
	e.ok("app", sid, "write", `{"path":"first.txt","content":"1"}`)
	e.ok("app", sid, "workspace_save", `{"message":"root"}`)
	branch := "agent/tester-bot-" + strings.ToLower(sid[:6])
	if got := e.show(branch, "first.txt"); got != "1" {
		t.Errorf("first.txt = %q", got)
	}
	// A session that saves nothing leaves no branch.
	sid2 := e.open("app", "")
	e.ok("app", sid2, "whoami", `{}`)
	e.end("app", sid2)
	if out := run(t, e.cache(), "for-each-ref", "--format=%(refname)"); strings.Count(out, "refs/heads/") != 1 {
		t.Errorf("refs = %q", out)
	}
}

func TestEndParksWhenThePublishFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.open("app", "?branch=agent/park")
	e.ok("app", sid, "write", `{"path":"p.txt","content":"p"}`)
	e.ok("app", sid, "workspace_save", `{"message":"p"}`)
	// Someone else moves the branch in the cache: the session's next publish is not a fast-forward.
	main := run(t, e.cache(), "rev-parse", "refs/heads/main")
	other := run(t, e.cache(), "commit-tree", "-p", main, "-m", "other", main+"^{tree}")
	run(t, e.cache(), "update-ref", "refs/heads/agent/park", other)
	e.ok("app", sid, "write", `{"path":"q.txt","content":"q"}`)
	if out, isErr := e.call("app", sid, "workspace_save", `{"message":"q"}`); !isErr || !strings.Contains(out, "does not have") {
		t.Errorf("save = %q", out)
	}
	e.end("app", sid)
	if _, err := os.Stat(filepath.Join(e.sessionDir(sid), "work", "q.txt")); err != nil {
		t.Errorf("a parked session keeps its directory: %v", err)
	}
}

func TestScratch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "")
	status, _, msgs := e.post("/notes/mcp?branch=agent/x", "", initBody)
	if status != http.StatusBadRequest || len(msgs) != 1 || !strings.Contains(msgs[0].Error.Message, "no git workspace") {
		t.Errorf("?branch= on scratch: %d %+v", status, msgs)
	}
	sid := e.open("notes", "")
	if out, isErr := e.call("notes", sid, "workspace_save", `{"message":"x"}`); !isErr || !strings.Contains(out, "no tool") {
		t.Errorf("a scratch kind has no workspace_save: %q", out)
	}
	e.ok("notes", sid, "write", `{"path":"n.txt","content":"n"}`)
	if ws := e.status("notes", sid); ws["mode"] != "scratch" {
		t.Errorf("status = %v", ws)
	}
	dir := filepath.Join(e.state, "projects", "notes", "sessions", sid)
	if _, err := os.Stat(filepath.Join(dir, "work", "n.txt")); err != nil {
		t.Fatal(err)
	}
	e.end("notes", sid)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("a scratch directory must go: %v", err)
	}
}

func TestDirectFetchFailureIsNotFatal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, filepath.Join(t.TempDir(), "missing.git"))
	sid := e.open("app", "")
	e.ok("app", sid, "write", `{"path":"x.txt","content":"x"}`)
	e.ok("app", sid, "workspace_save", `{"message":"x"}`)
	if !strings.Contains(e.log.String(), "cannot fetch") {
		t.Errorf("log = %s", e.log.String())
	}
}

func TestNoRepoNoFetch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "")
	sid := e.open("app", "")
	e.ok("app", sid, "whoami", `{}`)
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
	} {
		if got := workspace.Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
	if got := workspace.DefaultBranch("X", "ABCDEFGHIJ"); got != "agent/x-abcdef" {
		t.Errorf("DefaultBranch = %q", got)
	}
	if got := workspace.Slug("`a{z/0:9@Z"); got != "a-z-0-9-z" {
		t.Errorf("Slug of the characters next to the ranges = %q", got)
	}
	if got := workspace.DefaultBranch("X", "ABCDEF"); got != "agent/x-abcdef" {
		t.Errorf("DefaultBranch of a six-letter id = %q", got)
	}
	if got := workspace.DefaultBranch("X", "AB"); got != "agent/x-ab" {
		t.Errorf("DefaultBranch of a short id = %q", got)
	}
}

func TestEnsureCacheTwice(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, err := workspace.EnsureCache(context.Background(), git, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := workspace.EnsureCache(context.Background(), git, dir)
	if err != nil || a != b {
		t.Fatalf("second EnsureCache = %q, %v", b, err)
	}
	if got := run(t, a, "config", "gc.auto"); got != "0" {
		t.Errorf("gc.auto = %q", got)
	}
	if _, err := workspace.EnsureCache(context.Background(), git, "/proc/switchboard-cannot-write"); err == nil {
		t.Error("an unwritable folder must fail")
	}
	// A folder in the cache's place that is not a repository.
	bad := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bad, "cache.git", "junk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.EnsureCache(context.Background(), git, bad); err == nil {
		t.Error("a folder that is not a repository must fail")
	}
	// Many sessions at once: one makes the cache, and every one gets it.
	many := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			if _, err := workspace.EnsureCache(context.Background(), git, many); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
