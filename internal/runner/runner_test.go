package runner

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, runnertest.Commands)
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

const wait = 30 * time.Second

type env struct {
	cfg     Config
	srv     *Server
	fakeDir string
}

// shortDir is a temporary folder with a short path, as a socket path must be short. t.TempDir holds the test's name.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rn") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := shortDir(t)
	fake := filepath.Join(dir, "fake")
	state := filepath.Join(dir, "state")
	for _, d := range []string{fake, filepath.Join(state, "projects", "app", "sessions", "S1", "work"), filepath.Join(state, "probe", "code", "work")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		Socket: filepath.Join(dir, "r.sock"), SocketUser: "switchboard", StateDir: state, Group: "switchboard",
		SystemdRun: runnertest.Link(t, fake, "systemd-run"), Systemctl: runnertest.Link(t, fake, "systemctl"),
		Kinds: map[string]Kind{"code": testKind(t), "slow": {User: "switchboard-server", Server: serve(testmcp.ModeServe), Cache: &Command{Command: testcmd.Command(t, "wait")}}},
	}
	if err := cfg.complete(); err != nil {
		t.Fatal(err)
	}
	l, err := Listen(context.Background(), cfg, os.Getuid(), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, slog.New(slog.DiscardHandler))
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = l.Close() })
	return &env{cfg: cfg, srv: srv, fakeDir: fake}
}

// serve is the command of the fake server in mode.
func serve(mode string) Command {
	return Command{Command: []string{os.Args[0]}, Env: map[string]string{testmcp.EnvVar: mode}}
}

// testKind is the kind "code" of the tests: the fake server, an endpoint whose server ignores SIGTERM, a sidecar, and
// two builders.
func testKind(t *testing.T) Kind {
	t.Helper()
	return Kind{
		User: "switchboard-server", MemoryMax: "1G", TasksMax: "64", Server: serve(testmcp.ModeServe),
		Endpoints: map[string]Endpoint{"stubborn": {Server: serve(testmcp.ModeStubborn)}},
		Sidecars: map[string]Command{"engine": {Command: []string{os.Args[0]}, Env: map[string]string{
			testmcp.EnvVar: testmcp.ModeSidecar, testmcp.SocketVar: "{sidecar.engine.socket}",
		}}},
		Cache: &Command{Command: testcmd.Command(t, "write", "{out}/a.txt", "made\n", "3")},
		View:  &Command{Command: testcmd.Command(t, "exit", "0")},
	}
}

// work is the working folder of the session S1.
func (e *env) work() string {
	return filepath.Join(e.cfg.StateDir, "projects", "app", "sessions", "S1", "work")
}

// request is a request for the server of the session S1, or of one of its endpoints.
func (e *env) request(endpoint string) Request {
	return Request{Kind: "code", Project: "app", Session: "S1", Endpoint: endpoint, Grace: 2 * time.Second}
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	return c
}

func whoami(t *testing.T, p *child.Process) testmcp.Whoami {
	t.Helper()
	if _, err := p.Call(ctx(t), "initialize", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	m, err := p.Call(ctx(t), "tools/call", json.RawMessage(`{"name":"whoami"}`))
	if err != nil || m.Error != nil {
		t.Fatalf("whoami: %v %+v", err, m.Error)
	}
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	var w testmcp.Whoami
	if err := json.Unmarshal(m.Result, &r); err != nil || json.Unmarshal([]byte(r.Content[0].Text), &w) != nil {
		t.Fatalf("whoami result %s", m.Result)
	}
	return w
}

func TestSpawnRunsTheServerThroughSystemdRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := e.request("")
	p, err := Start(ctx(t), e.cfg.Socket, req, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	w := whoami(t, p)
	if w.Dir != e.work() || w.Env["SWITCHBOARD_SESSION"] != "S1" {
		t.Fatalf("whoami = %+v", w)
	}
	b, err := os.ReadFile(filepath.Join(e.fakeDir, "switchboard-s1.service.args"))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(b), "\n")
	session := filepath.Join(e.cfg.StateDir, "projects", "app", "sessions", "S1")
	for _, want := range []string{
		"--pipe", "--property=User=switchboard-server", "--property=Group=switchboard",
		"--property=TemporaryFileSystem=" + e.cfg.StateDir, "--property=BindPaths=" + session,
		"--property=BindReadOnlyPaths=-" + filepath.Join(e.cfg.StateDir, "projects", "app", "samples"),
		"--property=MemoryMax=1073741824", "--property=TasksMax=64", "--property=TimeoutStopSec=2000ms", "--property=NoNewPrivileges=yes",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("no %s in %v", want, args)
		}
	}
	// A second spawn of the same session is refused while the first runs.
	if _, _, err := Spawn(ctx(t), e.cfg.Socket, req); err == nil || !strings.Contains(err.Error(), "runs already") {
		t.Errorf("second spawn: %v", err)
	}
	p.Stop(2 * time.Second)
	if p.Err() != nil {
		t.Errorf("err = %v", p.Err())
	}
}

func TestTerminateAndKillGoThroughSystemctl(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p, err := Start(ctx(t), e.cfg.Socket, e.request("stubborn"), child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	whoami(t, p) // The stubborn fake handles SIGTERM by now.
	start := time.Now()
	p.Stop(100 * time.Millisecond)
	if time.Since(start) > wait {
		t.Fatal("not stopped")
	}
	// The unit has ended, so a signal for it is refused. Stop closes its end at once after the kill, and the runner
	// lets the unit go when systemd-run exits, a little later.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		err := Signal(ctx(t), e.cfg.Socket, "switchboard-s1.service", "TERM")
		if err != nil && strings.Contains(err.Error(), "not started by this runner") {
			return
		}
		select {
		case <-ctx(t).Done():
			t.Fatalf("signal after the end: %v", err)
		case <-tick.C:
		}
	}
}

func TestProbe(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := filepath.Join(e.cfg.StateDir, "probe", "code")
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := Start(ctx(t), e.cfg.Socket, Request{Kind: "code", Probe: true}, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if w := whoami(t, p); w.Dir != filepath.Join(dir, "work") {
		t.Fatalf("dir = %s", w.Dir)
	}
	p.Stop(time.Second)
	if _, err := os.Stat(filepath.Join(e.fakeDir, "switchboard-probe-code.service.args")); err != nil {
		t.Fatal(err)
	}
}

func TestProbeOfAnEndpointHasAUnitOfItsOwn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := filepath.Join(e.cfg.StateDir, "probe", "code", "endpoints", "stubborn", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	p, err := Start(ctx(t), e.cfg.Socket, Request{Kind: "code", Probe: true, Endpoint: "stubborn"}, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	w := whoami(t, p)
	p.Stop(time.Second)

	if w.Dir != dir {
		t.Errorf("dir = %s", w.Dir)
	}
	if _, err := os.Stat(filepath.Join(e.fakeDir, "switchboard-probe-code_stubborn.service.args")); err != nil {
		t.Errorf("unit: %v", err)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	session := filepath.Join(e.cfg.StateDir, "projects", "app", "sessions")
	if err := os.Symlink(filepath.Join(session, "S1"), filepath.Join(session, "S2")); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(r *Request){
		"not in the runner":              func(r *Request) { r.Kind = "other" },
		"not inside the session":         func(r *Request) { r.Workdir = e.cfg.StateDir },
		"goes through a symlink":         func(r *Request) { r.Session = "S2" },
		"no such file":                   func(r *Request) { r.Session = "S3" },
		"a project and a session":        func(r *Request) { r.Project = "../x" },
		"is not a name":                  func(r *Request) { r.Kind = "Code" },
		"is not a folder":                func(r *Request) { r.Workdir = filepath.Join(session, "S1", "work", "file") },
		"must be clean":                  func(r *Request) { r.Workdir = filepath.Join(session, "S1", "work") + "/../../S2" },
		"control character":              func(r *Request) { r.Client = "a\rb" },
		"only a build has vars":          func(r *Request) { r.Vars = map[string]string{VarCommit: "x"} },
		"builder \"other\" is not known": func(r *Request) { r.Builder = "other" },
		"sidecar \"Bad\" is not a name":  func(r *Request) { r.Sidecar = "Bad" },
		"or the request is a build":      func(r *Request) { r.Sidecar = "engine"; r.Builder = BuilderView },
		"has no endpoint \"cli\"":        func(r *Request) { r.Endpoint = "cli"; r.Probe = true },
		"has no sidecar \"other\"":       func(r *Request) { r.Sidecar = "other" },
		"endpoint \"a_b\" is not a name": func(r *Request) { r.Endpoint = "a_b"; r.Probe = true },
	} {
		req := e.request("")
		change(&req)
		if name == "is not a folder" {
			if err := os.WriteFile(req.Workdir, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := Spawn(ctx(t), e.cfg.Socket, req); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	for _, r := range []Request{{Op: "other"}, {Op: OpSignal, Unit: "sshd.service", Signal: "TERM"}, {Op: OpSignal, Unit: "switchboard-x.service", Signal: "HUP"}} {
		c, _, err := roundTrip(ctx(t), e.cfg.Socket, r)
		if err == nil {
			_ = c.Close()
			t.Errorf("%+v was not refused", r)
		}
	}
	// A line that is not JSON.
	var d net.Dialer
	c, err := d.DialContext(ctx(t), "unix", e.cfg.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("not json\n")); err != nil {
		t.Fatal(err)
	}
	if line, err := readLine(c); err != nil || !strings.Contains(string(line), "error") {
		t.Errorf("answer = %s, %v", line, err)
	}
}

func TestSidecarRunsInAUnitOfItsOwn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sockets := SocketDir(e.cfg.StateDir, "S1")
	if err := os.MkdirAll(sockets, 0o700); err != nil {
		t.Fatal(err)
	}
	req := e.request("")
	req.Sidecar = "engine"
	var out strings.Builder
	sc, err := StartSidecar(ctx(t), e.cfg.Socket, req, &out)
	if err != nil {
		t.Fatal(err)
	}
	waitDial(t, filepath.Join(sockets, "engine.sock"))
	unit := SidecarUnit("S1", "engine")
	b, err := os.ReadFile(filepath.Join(e.fakeDir, unit+".args")) //nolint:gosec // G304: a test folder.
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(b), "\n")
	for _, want := range []string{"--property=User=switchboard-server", "--property=BindPaths=" + sockets, "--property=ReadWritePaths=" + sockets} {
		if !slices.Contains(args, want) {
			t.Errorf("no %s in %v", want, args)
		}
	}
	// The sidecar's unit takes the binds of the session's locked paths.
	board := filepath.Join(e.work(), "board")
	if err := os.WriteFile(board, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Bind(ctx(t), e.cfg.Socket, unit, board, true); err != nil {
		t.Errorf("bind: %v", err)
	}

	sc.Signal(false)
	select {
	case <-sc.Done():
	case <-ctx(t).Done():
		t.Fatal("the sidecar did not stop")
	}
	if sc.Err() == nil {
		t.Error("a stopped sidecar has no reason")
	}
	if !strings.Contains(out.String(), "sidecar listening") {
		t.Errorf("the sidecar's output did not arrive: %q", out.String())
	}
}

func TestSidecarStopsWhenTheGatewayGoes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sockets := SocketDir(e.cfg.StateDir, "S1")
	if err := os.MkdirAll(sockets, 0o700); err != nil {
		t.Fatal(err)
	}
	req := e.request("")
	req.Sidecar = "engine"
	sc, err := StartSidecar(ctx(t), e.cfg.Socket, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDial(t, filepath.Join(sockets, "engine.sock"))
	b, err := os.ReadFile(filepath.Join(e.fakeDir, SidecarUnit("S1", "engine")+".pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}

	// The gateway dies: its end of the connection closes, and it sends no signal.
	_ = sc.(*remoteSidecar).conn.Close()

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for syscall.Kill(pid, 0) == nil {
		select {
		case <-ctx(t).Done():
			t.Fatal("the sidecar outlived the gateway's connection")
		case <-tick.C:
		}
	}
}

// waitDial waits until a unix socket takes a connection.
func waitDial(t *testing.T, path string) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var d net.Dialer
	for {
		if c, err := d.DialContext(ctx(t), "unix", path); err == nil {
			_ = c.Close()
			return
		}
		select {
		case <-ctx(t).Done():
			t.Fatalf("no socket at %s", path)
		case <-tick.C:
		}
	}
}

func TestUnitsOfABuildGetNoSocketFolder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	project := filepath.Join(e.cfg.StateDir, "projects", "app")
	for _, d := range []string{SocketDir(e.cfg.StateDir, "B1"), BuildDir(project, "B1")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	args, err := e.srv.spawnArgs(&Request{Kind: "code", Project: "app", Session: "B1", Builder: BuilderView, Vars: map[string]string{VarCommit: commit}})
	if err != nil {
		t.Fatal(err)
	}
	binds := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return !strings.HasPrefix(a, "--property=BindPaths=") })
	if !slices.Equal(binds, []string{"--property=BindPaths=" + BuildDir(project, "B1")}) {
		t.Errorf("a build binds more than its own folder: %v", binds)
	}
}

func TestUnitArgsWithoutLimits(t *testing.T) {
	t.Parallel()
	args := UnitArgs(UnitSpec{Unit: "u", User: "x", Group: "g", StateDir: "/s", SessionDir: "/s/a", Workdir: "/s/a", Env: []string{"B=2", "A=1"}, Command: []string{"/bin/x", "y"}})
	if slices.ContainsFunc(args, func(a string) bool {
		return strings.Contains(a, "MemoryMax") || strings.Contains(a, "TasksMax") || strings.Contains(a, "TimeoutStopSec")
	}) {
		t.Errorf("limits in %v", args)
	}
	tail := args[len(args)-5:]
	if !slices.Equal(tail, []string{"--setenv=A=1", "--setenv=B=2", "--", "/bin/x", "y"}) {
		t.Errorf("tail = %v", tail)
	}
}

func TestConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "c.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const top, srv = `"socket":"/r.sock","socketUser":"gw","stateDir":"/s","group":"g"`, `"server":{"command":["/bin/s"]}`
	c, err := LoadConfig(write(`{` + top + `,"kinds":{"a":{"user":"u",` + srv + `}}}`))
	if err != nil || c.SystemdRun != "systemd-run" || c.Systemctl != "systemctl" {
		t.Fatalf("config = %+v, %v", c, err)
	}
	for body, want := range map[string]string{
		`{"socket":"r.sock","stateDir":"/s","group":"g","kinds":{"a":{"user":"u",` + srv + `}}}`: "absolute socket",
		`{` + top + `}`: "no kinds",
		`{` + top + `,"kinds":{"a":{"user":"root",` + srv + `}}}`:                                             "neither root",
		`{` + top + `,"kinds":{"a":{"user":"gw",` + srv + `}}}`:                                               "nor the socketUser",
		`{"socket":"/r.sock","stateDir":"/s","group":"g","kinds":{"a":{"user":"u",` + srv + `}}}`:             "socketUser is required",
		`{` + top + `,"kinds":{"a":{"user":"u","memoryMax":"lots",` + srv + `}}}`:                             "memoryMax",
		`{` + top + `,"kinds":{},"extra":1}`:                                                                  "unknown field",
		`{` + top + `,"kinds":{"a":{"user":"u"}}}`:                                                            "kind a: server.command must start with an absolute path",
		`{` + top + `,"kinds":{"a":{"user":"u",` + srv + `,"sidecars":{"x":{}}}}}`:                            "sidecars.x.command",
		`{` + top + `,"kinds":{"a":{"user":"u",` + srv + `,"sidecars":{"X":{"command":["/x"]}}}}}`:            "sidecar \"X\"",
		`{` + top + `,"kinds":{"a":{"user":"u",` + srv + `,"endpoints":{"e":{"server":{"command":["e"]}}}}}}`: "endpoints.e.server.command",
		`{` + top + `,"kinds":{"a":{"user":"u",` + srv + `,"cache":{"command":["c"]},"view":{}}}}`:            "cache.command",
		`{` + top + `,"kinds":{"a":{"user":"u",` + srv + `,"view":{}}}}`:                                      "view.command",
	} {
		if _, err := LoadConfig(write(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", body, err)
		}
	}
	if _, err := LoadConfig(filepath.Join(dir, "none.json")); err == nil {
		t.Error("a missing file was read")
	}
}

func TestListenFailsWhenTheGroupCannotBeSet(t *testing.T) {
	t.Parallel()
	dir := shortDir(t)
	cfg := Config{Socket: filepath.Join(dir, "r.sock")}
	_, err := Listen(context.Background(), cfg, os.Getuid(), func(string) error { return os.ErrPermission })
	if err == nil || !strings.Contains(err.Error(), "socket mode") {
		t.Fatalf("err = %v", err)
	}
	if _, err := Listen(context.Background(), Config{Socket: filepath.Join(dir, "none", "r.sock")}, os.Getuid(), nil); err == nil {
		t.Fatal("listen in a missing folder worked")
	}
}

// commit is a commit id that a view's build may name.
var commit = strings.Repeat("c", 40)

// build gives a request for the view's build id of project app, and makes its folder.
func (e *env) build(t *testing.T, id string) (Request, string) {
	t.Helper()
	dir := BuildDir(filepath.Join(e.cfg.StateDir, "projects", "app"), id)
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	return Request{Kind: "code", Project: "app", Session: id, Builder: BuilderView, Vars: map[string]string{VarCommit: commit}}, dir
}

// cacheVars are the vars of a cache build of the sample a.bin of project app.
func (e *env) cacheVars() map[string]string {
	sample := filepath.Join(e.cfg.StateDir, "projects", "app", "samples", "a.bin")
	return map[string]string{VarSample: sample, VarName: "a.bin", VarSHA256: strings.Repeat("a", 64)}
}

func TestBuildReportsTheExitCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req, dir := e.build(t, "B1")
	req.Builder, req.Vars = BuilderCache, e.cacheVars()
	code, err := Build(ctx(t), e.cfg.Socket, req)
	if err != nil || code != 3 {
		t.Fatalf("code %d, err %v", code, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "out", "a.txt")) //nolint:gosec // G304: the test's own folder.
	if err != nil || string(b) != "made\n" {
		t.Fatalf("out = %q, %v", b, err)
	}
	b, err = os.ReadFile(filepath.Join(e.fakeDir, "switchboard-build-b1.service.args"))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(b), "\n")
	for _, want := range []string{"--wait", "--property=PrivateNetwork=yes", "--property=BindPaths=" + dir} {
		if !slices.Contains(args, want) {
			t.Errorf("no %s in %v", want, args)
		}
	}
	if slices.Contains(args, "--pipe") {
		t.Errorf("a build has no pipe: %v", args)
	}
	req, _ = e.build(t, "B2")
	if code, err := Build(ctx(t), e.cfg.Socket, req); err != nil || code != 0 {
		t.Fatalf("code %d, err %v", code, err)
	}
}

func TestBuildIsKilledWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req, _ := e.build(t, "B3")
	req.Kind, req.Builder, req.Vars = "slow", BuilderCache, e.cacheVars()
	c, cancel := context.WithTimeout(ctx(t), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	code, err := Build(c, e.cfg.Socket, req)
	if err != nil || code != -1 {
		t.Fatalf("code %d, err %v", code, err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("the build was not killed")
	}
}

func TestBuildRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req, _ := e.build(t, "B4")
	req.Probe = true
	if _, err := Build(ctx(t), e.cfg.Socket, req); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("probe and build: %v", err)
	}
	req, _ = e.build(t, "B5")
	req.Workdir = filepath.Join(e.cfg.StateDir, "projects", "app", "sessions", "S1", "work")
	if _, err := Build(ctx(t), e.cfg.Socket, req); err == nil {
		t.Error("a build with a working folder ran")
	}
}

func TestLockedPathsAndBind(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := e.request("")
	board := filepath.Join(e.work(), "boards", "main")
	if err := os.MkdirAll(board, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(e.work(), "link")
	if err := os.Symlink(e.cfg.StateDir, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(e.work(), "missing")
	req.Locked = []string{board, missing, link, e.cfg.StateDir}
	p, err := Start(ctx(t), e.cfg.Socket, req, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(time.Second)
	whoami(t, p)
	b, err := os.ReadFile(filepath.Join(e.fakeDir, "switchboard-s1.service.args"))
	if err != nil {
		t.Fatal(err)
	}
	// The unit resolves a locked path in its own view, so a link in it brings in nothing, and can be locked too.
	args := strings.Split(string(b), "\n")
	for p, locked := range map[string]bool{board: true, missing: true, link: true, e.cfg.StateDir: false} {
		if slices.Contains(args, "--property=ReadOnlyPaths=-"+p) != locked {
			t.Errorf("%s locked = %v, want %v: %v", p, !locked, locked, args)
		}
	}
	unit := SessionUnit("S1")
	if err := Bind(ctx(t), e.cfg.Socket, unit, board, false); err != nil {
		t.Fatal(err)
	}
	if err := Bind(ctx(t), e.cfg.Socket, unit, board, true); err != nil {
		t.Fatal(err)
	}
	if err := Bind(ctx(t), e.cfg.Socket, unit, missing, true); err != nil {
		t.Errorf("bind of a missing path: %v", err)
	}
	b, err = os.ReadFile(filepath.Join(e.fakeDir, unit+".binds")) //nolint:gosec // G304: the test's own folder.
	if err != nil {
		t.Fatal(err)
	}
	want := "bind -- " + unit + " " + board + " " + board + "\nbind --read-only -- " + unit + " " + board + " " + board + "\n"
	if string(b) != want {
		t.Errorf("binds = %q, want %q", b, want)
	}
	for path, msg := range map[string]string{
		link:               "is a link",
		e.cfg.StateDir:     "not inside the unit's folder",
		e.work() + "/a/..": "clean absolute path",
		"boards":           "clean absolute path",
	} {
		if err := Bind(ctx(t), e.cfg.Socket, unit, path, true); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("bind %s = %v, want %q", path, err, msg)
		}
	}
	if err := Bind(ctx(t), e.cfg.Socket, "switchboard-probe-code.service", board, true); err == nil {
		t.Error("bind in a unit that does not run")
	}
	bad := e.request("")
	bad.Session, bad.Locked = "S2", []string{"relative"}
	if _, _, err := Spawn(ctx(t), e.cfg.Socket, bad); err == nil || !strings.Contains(err.Error(), "not clean and absolute") {
		t.Errorf("a relative locked path: %v", err)
	}
}

func TestRemoteUsage(t *testing.T) {
	t.Parallel()
	CgroupRoot = t.TempDir()
	dir := filepath.Join(CgroupRoot, "switchboard-x.service")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"memory.current": "2048\n", "cpu.stat": "usage_usec 10\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if u, err := (&remote{unit: "switchboard-x.service"}).Usage(); err != nil || u.Memory != 2048 {
		t.Errorf("usage = %+v, %v", u, err)
	}
}

func TestPingAnswersAndStartsNoUnit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	err := Ping(ctx(t), e.cfg.Socket)
	if err != nil {
		t.Fatalf("ping of a live runner: %v", err)
	}
	if units, _ := filepath.Glob(filepath.Join(e.fakeDir, "*.args")); len(units) != 0 {
		t.Errorf("a ping started units: %v", units)
	}
}

func TestPingFailsWhenNoRunnerListens(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(t.TempDir(), "none.sock")

	err := Ping(ctx(t), socket)

	if err == nil {
		t.Fatal("a ping without a runner gave no error")
	}
}

func TestLockedPathThatSystemdWouldReadAsAListIsLeftOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := e.request("")
	// "x:/etc" reads as "bind x at /etc", and "a b" as two paths.
	for _, d := range []string{"x", "x:/etc", "a b"} {
		if err := os.MkdirAll(filepath.Join(e.work(), d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	req.Locked = []string{filepath.Join(e.work(), "x:/etc"), filepath.Join(e.work(), "a b")}

	p, err := Start(ctx(t), e.cfg.Socket, req, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(time.Second)
	whoami(t, p)

	b, err := os.ReadFile(filepath.Join(e.fakeDir, "switchboard-s1.service.args"))
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(arg, "--property=BindReadOnlyPaths=-"+e.work()) {
			t.Errorf("a path that systemd reads as a list is locked: %s", arg)
		}
	}
}

func TestEachBindFreezesTheSliceUntilItIsInPlace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := e.request("")
	board := filepath.Join(e.work(), "board")
	if err := errors.Join(os.Mkdir(board, 0o700), os.Symlink(e.cfg.StateDir, filepath.Join(e.work(), "link"))); err != nil {
		t.Fatal(err)
	}
	p, err := Start(ctx(t), e.cfg.Socket, req, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(time.Second)

	unit := SessionUnit("S1")
	errs := []error{
		Bind(ctx(t), e.cfg.Socket, unit, board, true),
		Bind(ctx(t), e.cfg.Socket, unit, filepath.Join(e.work(), "link", "projects"), true),
	}

	if errs[0] != nil || errs[1] == nil || !strings.Contains(errs[1].Error(), "is under one") {
		t.Errorf("binds = %v", errs)
	}
	b, err := os.ReadFile(filepath.Join(e.fakeDir, Slice+".freezer"))
	if err != nil || string(b) != "freeze\nthaw\nfreeze\nthaw\n" {
		t.Errorf("freezer = %q, %v", b, err)
	}
}

func TestABindIsRefusedUnlessTheUnitsOfTheSliceAreFrozen(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]string{"frozen state": Slice + ".freezer-state", "freeze": Slice + ".freezer-fails"} {
		e := newEnv(t)
		req := e.request("")
		board := filepath.Join(e.work(), "board")
		if err := errors.Join(os.Mkdir(board, 0o700), os.WriteFile(filepath.Join(e.fakeDir, file), []byte("running"), 0o600)); err != nil {
			t.Fatal(err)
		}
		p, err := Start(ctx(t), e.cfg.Socket, req, child.Spec{})
		if err != nil {
			t.Fatal(err)
		}

		err = Bind(ctx(t), e.cfg.Socket, SessionUnit("S1"), board, true)
		p.Stop(time.Second)

		if err == nil {
			t.Errorf("%s: a bind went on while the units ran", name)
		}
		if _, err := os.Stat(filepath.Join(e.fakeDir, SessionUnit("S1")+".binds")); err == nil {
			t.Errorf("%s: systemctl bind ran", name)
		}
	}
}

// command gives the command and the environment of systemd-run's arguments.
func command(args []string) (argv, env []string) {
	i := slices.Index(args, "--")
	for _, a := range args[:i] {
		if v, ok := strings.CutPrefix(a, "--setenv="); ok {
			env = append(env, v)
		}
	}
	return args[i+1:], env
}

func TestASpawnRunsTheCommandOfTheRunnersConfig(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sockets := SocketDir(e.cfg.StateDir, "S1")
	probe := filepath.Join(e.cfg.StateDir, "probe", "code")
	for _, d := range []string{sockets, filepath.Join(probe, "work")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	engine := filepath.Join(sockets, "engine.sock")
	session := []string{
		"SWITCHBOARD_CLIENT=agent 1", "SWITCHBOARD_HOME=" + filepath.Dir(e.work()) + "/home",
		"SWITCHBOARD_PROJECT=app", "SWITCHBOARD_SAMPLES=" + filepath.Join(e.cfg.StateDir, "projects", "app", "samples"),
		"SWITCHBOARD_SESSION=S1", "SWITCHBOARD_SIDECAR_ENGINE=" + engine, "SWITCHBOARD_WORKDIR=" + e.work(),
	}
	for name, tc := range map[string]struct {
		change func(r *Request)
		env    []string
	}{
		"the server":                       {func(*Request) {}, append([]string{testmcp.EnvVar + "=" + testmcp.ModeServe}, session...)},
		"an endpoint's server":             {func(r *Request) { r.Endpoint = "stubborn" }, append([]string{testmcp.EnvVar + "=" + testmcp.ModeStubborn}, slices.Insert(slices.Clone(session), 1, "SWITCHBOARD_ENDPOINT=stubborn")...)},
		"an endpoint of the kind's server": {func(r *Request) { r.Endpoint = "cli" }, append([]string{testmcp.EnvVar + "=" + testmcp.ModeServe}, slices.Insert(slices.Clone(session), 1, "SWITCHBOARD_ENDPOINT=cli")...)},
		"a sidecar":                        {func(r *Request) { r.Sidecar = "engine" }, append([]string{testmcp.EnvVar + "=" + testmcp.ModeSidecar, testmcp.SocketVar + "=" + engine}, session...)},
		"the kind's probe": {func(r *Request) { r.Probe, r.Project, r.Session, r.Client = true, "", "", "" }, []string{
			testmcp.EnvVar + "=" + testmcp.ModeServe, "SWITCHBOARD_HOME=" + probe + "/home", "SWITCHBOARD_PROBE=1",
			"SWITCHBOARD_PROJECT=code", "SWITCHBOARD_SIDECAR_ENGINE=" + SocketDir(e.cfg.StateDir, "probe") + "/engine.sock",
			"SWITCHBOARD_WORKDIR=" + probe + "/work",
		}},
	} {
		req := e.request("")
		req.Client = "agent 1"
		tc.change(&req)
		args, err := e.srv.spawnArgs(&req)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		slices.Sort(tc.env)
		if argv, env := command(args); !slices.Equal(argv, []string{os.Args[0]}) || !slices.Equal(env, tc.env) {
			t.Errorf("%s: argv %q, env %q, want env %q", name, argv, env, tc.env)
		}
	}
}

func TestTheTemplatesOfABuilderTakeOnlyValuesThatTheRunnerChecks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cfg := e.cfg
	cfg.Kinds = map[string]Kind{"re": {
		User: "u", Server: Command{Command: []string{"/bin/s"}},
		Cache: &Command{Command: []string{"/bin/b", "--in={sample}", "{out}", "{name}", "{sha256}"}, Env: map[string]string{"NAME": "{name}"}},
		View:  &Command{Command: []string{"/bin/r", "{src}", "{commit}"}},
	}, "bare": {User: "u", Server: Command{Command: []string{"/bin/s"}}}}
	srv := NewServer(cfg, slog.New(slog.DiscardHandler))
	project := filepath.Join(cfg.StateDir, "projects", "app")
	dir := BuildDir(project, "B1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sample, sum := filepath.Join(project, "samples", "fw.bin"), strings.Repeat("ab", 32)
	cache := func(sample, name, sum string) map[string]string {
		return map[string]string{VarSample: sample, VarName: name, VarSHA256: sum}
	}
	for name, tc := range map[string]struct {
		kind, builder string
		vars          map[string]string
		argv, env     []string
	}{
		"the cache's builder":        {"re", BuilderCache, cache(sample, "fw.bin", sum), []string{"/bin/b", "--in=" + sample, dir + "/out", "fw.bin", sum}, []string{"NAME=fw.bin"}},
		"a render's builder":         {"re", BuilderView, map[string]string{VarCommit: commit}, []string{"/bin/r", dir + "/src", commit}, nil},
		"a sample of another folder": {"re", BuilderCache, cache("/etc/shadow", "fw.bin", sum), nil, nil},
		"a sample that goes up":      {"re", BuilderCache, cache(project+"/samples/../x", "fw.bin", sum), nil, nil},
		"a name that is an option":   {"re", BuilderCache, cache(sample, "-rf", sum), nil, nil},
		"a sum that is not hex":      {"re", BuilderCache, cache(sample, "fw.bin", "x"), nil, nil},
		"a var of another builder":   {"re", BuilderView, map[string]string{VarCommit: commit, VarName: "fw.bin"}, nil, nil},
		"a commit that is not hex":   {"re", BuilderView, map[string]string{VarCommit: "HEAD"}, nil, nil},
		"a builder the kind lacks":   {"bare", BuilderView, map[string]string{VarCommit: commit}, nil, nil},
	} {
		req := Request{Kind: tc.kind, Project: "app", Session: "B1", Builder: tc.builder, Vars: tc.vars}
		args, err := srv.spawnArgs(&req)
		if (err == nil) != (tc.argv != nil) {
			t.Errorf("%s: err = %v", name, err)
			continue
		}
		if err != nil {
			continue
		}
		if argv, env := command(args); !slices.Equal(argv, tc.argv) || !slices.Equal(env, tc.env) {
			t.Errorf("%s: argv %q, env %q", name, argv, env)
		}
	}
}
