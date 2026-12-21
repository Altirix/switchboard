package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, runnertest.Commands, testcmd.Commands{"flood": flood})
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

// flood writes lines until its output closes or a signal ends it. It reads no input.
func flood([]string) int {
	line := bytes.Repeat([]byte("x"), 1<<10)
	line[len(line)-1] = '\n'
	for {
		if _, err := os.Stdout.Write(line); err != nil {
			return 1
		}
	}
}

const wait = 30 * time.Second

// token is the runner's token in the tests: as short as a token may be.
var token = strings.Repeat("t", MinToken)

// shortDir is a temporary folder with a short path, as a socket path must be short. t.TempDir holds the test's name.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rr") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func must(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatal(err)
	}
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	return c
}

// rig is a runner that has dialled a test gateway, and the gateway's client of it.
type rig struct {
	t      *testing.T
	ln     net.Listener
	check  func(Hello) error
	cfg    Config
	agent  *Agent
	client *Client
	hello  Hello
	fake   string
	logs   *syncBuffer
	// stop stops the runner, and returns when its Run has returned.
	stop func()
}

// serverKind is a kind whose server is the test MCP server.
func serverKind() Kind {
	return Kind{User: "web-user", MemoryMax: "1G", TasksMax: "64", Server: Command{
		Command: []string{os.Args[0]},
		Env:     map[string]string{testmcp.EnvVar: testmcp.ModeServe, "SWITCHBOARD_WORK": "{workspace}", "SWITCHBOARD_WHO": "{project}/{session}"},
	}}
}

// baseConfig is an insecure runner config with the kind "web", for a gateway at addr.
func baseConfig(t *testing.T, addr string) Config {
	t.Helper()
	dir := shortDir(t)
	fake := filepath.Join(dir, "fake")
	must(t, os.MkdirAll(fake, 0o700))
	tokenFile := filepath.Join(dir, "token")
	must(t, os.WriteFile(tokenFile, []byte(token+"\n"), 0o600))
	return Config{
		Gateway: "http://" + addr, Name: "web", TokenFile: tokenFile, Insecure: true, StateDir: filepath.Join(dir, "state"),
		Group: "switchboard", SystemdRun: runnertest.Link(t, fake, "systemd-run"), Systemctl: runnertest.Link(t, fake, "systemctl"),
		Kinds: map[string]Kind{"web": serverKind()},
	}
}

// newRig starts a runner with the config that edit makes, and lets it in when it has the right token.
func newRig(t *testing.T, edit func(*Config)) *rig {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx(t), "tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	cfg := baseConfig(t, ln.Addr().String())
	if edit != nil {
		edit(&cfg)
	}
	return rigWith(t, ln, cfg)
}

// newSharedRig starts a shared runner, the runner of the gateway's host, with the config that edit makes.
func newSharedRig(t *testing.T, edit func(*Config)) *rig {
	t.Helper()
	cfg := baseConfig(t, "")
	socket := filepath.Join(filepath.Dir(cfg.StateDir), "gw.sock")
	cfg.Gateway, cfg.Shared, cfg.Name, cfg.Insecure = "unix:"+socket, true, SharedName, false
	if edit != nil {
		edit(&cfg)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx(t), "unix", socket)
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return rigWith(t, ln, cfg)
}

// rigWith runs a runner with cfg, and lets it in on ln when it has the right token.
func rigWith(t *testing.T, ln net.Listener, cfg Config) *rig {
	t.Helper()
	must(t, errors.Join(cfg.completeAll()...))
	logs := &syncBuffer{}
	a, err := New(cfg, "test", slog.New(slog.NewTextHandler(logs, nil)))
	must(t, err)
	a.Retry = 20 * time.Millisecond
	runCtx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() {
		_ = a.Run(runCtx)
		close(ran)
	}()
	stop := func() {
		cancel()
		<-ran
	}
	t.Cleanup(stop)
	check := func(h Hello) error {
		if !SameToken(h.Token, []byte(token)) {
			return errors.New("wrong token")
		}
		return nil
	}
	c, err := ln.Accept()
	must(t, err)
	client, hello, err := Accept(ctx(t), c, check)
	r := &rig{t: t, ln: ln, check: check, cfg: cfg, agent: a, client: client, hello: hello, fake: filepath.Dir(cfg.SystemdRun), logs: logs, stop: stop}
	if err == nil {
		t.Cleanup(func() { _ = client.Close() })
	}
	return r
}

// reconnect drops the runner's connection, and lets in its next one.
func (r *rig) reconnect() *Client {
	r.t.Helper()
	_ = r.client.Close()
	c, err := r.ln.Accept()
	must(r.t, err)
	client, _, err := Accept(ctx(r.t), c, r.check)
	must(r.t, err)
	r.t.Cleanup(func() { _ = client.Close() })
	return client
}

// start starts the kind's server for session S1 of project app.
func (r *rig) start(req StartRequest) (*child.Process, error) {
	r.t.Helper()
	s, err := r.client.Start(ctx(r.t), req, child.Spec{})
	if err != nil {
		return nil, err
	}
	return s.Process, nil
}

func sessionReq(kind string) StartRequest {
	return StartRequest{Kind: kind, Project: "app", Session: "S1", Client: "agent", Grace: 2 * time.Second}
}

// whoami initializes the server and calls its whoami tool.
func whoami(t *testing.T, p *child.Process) testmcp.Whoami {
	t.Helper()
	if _, err := p.Call(ctx(t), "initialize", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	m, err := p.Call(ctx(t), "tools/call", json.RawMessage(`{"name":"whoami"}`))
	if err != nil || m.Error != nil {
		t.Fatalf("whoami: %v %+v", err, m.Error)
	}
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	var w testmcp.Whoami
	if err := json.Unmarshal(m.Result, &res); err != nil || json.Unmarshal([]byte(res.Content[0].Text), &w) != nil {
		t.Fatalf("whoami result %s", m.Result)
	}
	return w
}

// unitArgs reads the arguments that the fake systemd-run got for a unit.
func (r *rig) unitArgs(unit string) []string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.fake, unit+".args")) //nolint:gosec // G304: the fake's own record.
	must(r.t, err)
	return strings.Split(string(b), "\n")
}

// waitFor waits until cond holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-t.Context().Done():
			t.Fatal("test ended")
		}
	}
}

// syncBuffer is a buffer that the runner's log writes to while a test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// runsServer reports whether the agent's unit of the server of session s1 runs now.
func runsServer(a *Agent) bool {
	_, ok := a.own("switchboard-s1.service")
	return ok
}
