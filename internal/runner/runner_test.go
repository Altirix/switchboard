package runner

import (
	"context"
	"encoding/json"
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
	for _, d := range []string{fake, filepath.Join(state, "projects", "app", "sessions", "S1", "work"), filepath.Join(state, "probe", "code")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		Socket: filepath.Join(dir, "r.sock"), StateDir: state, Group: "switchboard",
		SystemdRun: runnertest.Link(t, fake, "systemd-run"), Systemctl: runnertest.Link(t, fake, "systemctl"),
		Kinds: map[string]Kind{"code": {User: "switchboard-server", MemoryMax: "1G", TasksMax: "64"}},
	}
	if err := cfg.complete(); err != nil {
		t.Fatal(err)
	}
	l, err := Listen(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, slog.New(slog.DiscardHandler))
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = l.Close() })
	return &env{cfg: cfg, srv: srv, fakeDir: fake}
}

func (e *env) request(mode string) Request {
	work := filepath.Join(e.cfg.StateDir, "projects", "app", "sessions", "S1", "work")
	return Request{
		Kind: "code", Project: "app", Session: "S1", Dir: work, Grace: 2 * time.Second,
		Command: []string{os.Args[0]}, Env: []string{testmcp.EnvVar + "=" + mode, "SWITCHBOARD_SESSION=S1"},
	}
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
	req := e.request(testmcp.ModeServe)
	p, err := Start(ctx(t), e.cfg.Socket, req, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	w := whoami(t, p)
	if w.Dir != req.Dir || w.Env["SWITCHBOARD_SESSION"] != "S1" {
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
	p, err := Start(ctx(t), e.cfg.Socket, e.request(testmcp.ModeStubborn), child.Spec{})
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
	p, err := Start(ctx(t), e.cfg.Socket, Request{
		Kind: "code", Probe: true, Dir: dir, Command: []string{os.Args[0]},
		Env: []string{testmcp.EnvVar + "=" + testmcp.ModeServe},
	}, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if w := whoami(t, p); w.Dir != dir {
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
	dir := filepath.Join(e.cfg.StateDir, "probe", "code", "endpoints", "cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	p, err := Start(ctx(t), e.cfg.Socket, Request{
		Kind: "code", Probe: true, Endpoint: "cli", Dir: dir, Command: []string{os.Args[0]},
		Env: []string{testmcp.EnvVar + "=" + testmcp.ModeServe},
	}, child.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	w := whoami(t, p)
	p.Stop(time.Second)

	if w.Dir != dir {
		t.Errorf("dir = %s", w.Dir)
	}
	if _, err := os.Stat(filepath.Join(e.fakeDir, "switchboard-probe-code_cli.service.args")); err != nil {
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
		"not inside the session":         func(r *Request) { r.Dir = e.cfg.StateDir },
		"goes through a symlink":         func(r *Request) { r.Session = "S2"; r.Dir = filepath.Join(session, "S2") },
		"no such file":                   func(r *Request) { r.Session = "S3"; r.Dir = filepath.Join(session, "S3") },
		"absolute path":                  func(r *Request) { r.Command = []string{"sh"} },
		"is not KEY=value":               func(r *Request) { r.Env = []string{"A-B=1"} },
		"a project and a session":        func(r *Request) { r.Project = "../x" },
		"is not a name":                  func(r *Request) { r.Kind = "Code" },
		"zero byte":                      func(r *Request) { r.Command = append(r.Command, "a\x00b") },
		"is not a folder":                func(r *Request) { r.Dir = filepath.Join(session, "S1", "work", "file") },
		"sidecar \"Bad\" is not a name":  func(r *Request) { r.Sidecar = "Bad" },
		"or the request is a build":      func(r *Request) { r.Sidecar = "engine"; r.Build = true },
		"or the request is not a probe":  func(r *Request) { r.Endpoint = "cli" },
		"endpoint \"a_b\" is not a name": func(r *Request) { r.Endpoint = "a_b"; r.Probe = true },
	} {
		req := e.request(testmcp.ModeServe)
		change(&req)
		if name == "is not a folder" {
			if err := os.WriteFile(req.Dir, nil, 0o600); err != nil {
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
	req := e.request(testmcp.ModeSidecar)
	req.Sidecar = "engine"
	req.Env = append(req.Env, testmcp.SocketVar+"="+filepath.Join(sockets, "engine.sock"))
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
	board := filepath.Join(req.Dir, "board")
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
	req := e.request(testmcp.ModeSidecar)
	req.Sidecar = "engine"
	req.Env = append(req.Env, testmcp.SocketVar+"="+filepath.Join(sockets, "engine.sock"))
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
	args, err := e.srv.spawnArgs(&Request{Kind: "code", Project: "app", Session: "B1", Build: true, Dir: BuildDir(project, "B1"), Command: []string{"/bin/true"}})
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
	c, err := LoadConfig(write(`{"socket":"/r.sock","stateDir":"/s","group":"g","kinds":{"a":{"user":"u"}}}`))
	if err != nil || c.SystemdRun != "systemd-run" || c.Systemctl != "systemctl" {
		t.Fatalf("config = %+v, %v", c, err)
	}
	for body, want := range map[string]string{
		`{"socket":"r.sock","stateDir":"/s","group":"g","kinds":{"a":{"user":"u"}}}`:                     "absolute socket",
		`{"socket":"/r.sock","stateDir":"/s","group":"g"}`:                                               "no kinds",
		`{"socket":"/r.sock","stateDir":"/s","group":"g","kinds":{"a":{"user":"root"}}}`:                 "not root",
		`{"socket":"/r.sock","stateDir":"/s","group":"g","kinds":{"a":{"user":"u","memoryMax":"lots"}}}`: "memoryMax",
		`{"socket":"/r.sock","stateDir":"/s","group":"g","kinds":{},"extra":1}`:                          "unknown field",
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
	_, err := Listen(context.Background(), cfg, func(string) error { return os.ErrPermission })
	if err == nil || !strings.Contains(err.Error(), "socket mode") {
		t.Fatalf("err = %v", err)
	}
	if _, err := Listen(context.Background(), Config{Socket: filepath.Join(dir, "none", "r.sock")}, nil); err == nil {
		t.Fatal("listen in a missing folder worked")
	}
}

func (e *env) build(t *testing.T, id string, command []string) (Request, string) {
	t.Helper()
	dir := BuildDir(filepath.Join(e.cfg.StateDir, "projects", "app"), id)
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	return Request{Kind: "code", Project: "app", Session: id, Dir: dir, Command: command}, dir
}

func TestBuildReportsTheExitCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req, dir := e.build(t, "B1", testcmd.Command(t, "write", "out/a.txt", "made\n", "3"))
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
	req, _ = e.build(t, "B2", testcmd.Command(t, "exit", "0"))
	if code, err := Build(ctx(t), e.cfg.Socket, req); err != nil || code != 0 {
		t.Fatalf("code %d, err %v", code, err)
	}
}

func TestBuildIsKilledWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req, _ := e.build(t, "B3", testcmd.Command(t, "wait"))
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
	req, _ := e.build(t, "B4", testcmd.Command(t, "exit", "0"))
	req.Probe = true
	if _, err := Build(ctx(t), e.cfg.Socket, req); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("probe and build: %v", err)
	}
	req, _ = e.build(t, "B5", testcmd.Command(t, "exit", "0"))
	req.Dir = filepath.Join(e.cfg.StateDir, "projects", "app", "sessions", "S1", "work")
	if _, err := Build(ctx(t), e.cfg.Socket, req); err == nil {
		t.Error("a build outside its folder ran")
	}
}

func TestLockedPathsAndBind(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := e.request(testmcp.ModeServe)
	board := filepath.Join(req.Dir, "boards", "main")
	if err := os.MkdirAll(board, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(req.Dir, "link")
	if err := os.Symlink(e.cfg.StateDir, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(req.Dir, "missing")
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
	args := strings.Split(string(b), "\n")
	if !slices.Contains(args, "--property=BindReadOnlyPaths=-"+board) {
		t.Errorf("the board is not locked: %v", args)
	}
	for _, not := range []string{missing, link, e.cfg.StateDir} {
		if slices.Contains(args, "--property=BindReadOnlyPaths=-"+not) {
			t.Errorf("%s is locked", not)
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
		link:              "is a link",
		e.cfg.StateDir:    "not inside the unit's folder",
		req.Dir + "/a/..": "clean absolute path",
		"boards":          "clean absolute path",
	} {
		if err := Bind(ctx(t), e.cfg.Socket, unit, path, true); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("bind %s = %v, want %q", path, err, msg)
		}
	}
	if err := Bind(ctx(t), e.cfg.Socket, "switchboard-probe-code.service", board, true); err == nil {
		t.Error("bind in a unit that does not run")
	}
	bad := e.request(testmcp.ModeServe)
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
	req := e.request(testmcp.ModeServe)
	// "x:/etc" reads as "bind x at /etc", and "a b" as two paths.
	for _, d := range []string{"x", "x:/etc", "a b"} {
		if err := os.MkdirAll(filepath.Join(req.Dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	req.Locked = []string{filepath.Join(req.Dir, "x:/etc"), filepath.Join(req.Dir, "a b")}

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
		if strings.HasPrefix(arg, "--property=BindReadOnlyPaths=-"+req.Dir) {
			t.Errorf("a path that systemd reads as a list is locked: %s", arg)
		}
	}
}
