package units

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/wire/relayapi"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
	"github.com/Altirix/switchboard/internal/units"
)

func TestMain(m *testing.M) {
	testcmd.Main(runnertest.Commands)
	testmcp.MainIfChild()
	// No relay answers a sync in these tests, and a test that fails must not wait five minutes for a push report in
	// its cleanup.
	workspace.SyncWait = 10 * time.Millisecond
	relaycap.PushWait = 2 * time.Second
	os.Exit(m.Run())
}

type env struct {
	cfg gateway.Config
	srv *gateway.Server
	mcp *mcptest.Client
	cap *Capability
	// fake is the folder of the runner fakes' records, when the gateway has a runner.
	fake string
}

// remote makes the project's "GitHub" with two boards and a README on main.
const unitsConfig = `{"discover":[{"match":"boards/*/*.kicad_pcb","id":"board:{stem}","paths":["{dir}/"]}],
	"samples":{"paths":["notes/{sha8}/"]},
	"claims":[{"tool":"write","arg":"path","kind":"path"},{"tool":"echo","arg":"target.sample","kind":"sample"},{"tool":"slow","arg":"unit","kind":"unit"},{"tool":"nothing","arg":"address","kind":"range"}],
	"readOnly":["whoami","ask","exit"],
	"submit":{"checks":[{"tool":"check","arguments":{"unit":"{unit}","path":"{path}"}}]}}`

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, false, false)
}

// newEnvWith makes the test gateway. With relay, the kind also has the relay capability. No relay runs: the test
// writes the reports.
func newEnvWith(t *testing.T, relay, withRunner bool) *env {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	caps, listener, fake := `"workspace","store","units"`, "", ""
	if withRunner {
		var socket string
		socket, fake = startRunner(t, state)
		listener = `"runner":{"socket":"` + socket + `"},`
	}
	if relay {
		secret := filepath.Join(dir, "secret")
		if err := os.WriteFile(secret, []byte("a-secret-of-thirty-two-characters"), 0o600); err != nil {
			t.Fatal(err)
		}
		caps, listener = `"relay",`+caps, listener+`"relay":{"listen":"y","secretFile":"`+secret+`"},`
	}
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",` + listener + `
		"kinds":{"eda":{"capabilities":[` + caps + `],"workspace":"git","projects":true,"units":` + unitsConfig + `,
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var capability *Capability
	srv, err := gateway.New(cfg, gateway.Options{Capabilities: map[string]gateway.Factory{
		workspace.Name: workspace.New, storecap.Name: storecap.New, relaycap.Name: relaycap.New,
		Name: func(env gateway.CapabilityEnv) (gateway.Capability, error) {
			c, err := New(env)
			capability, _ = c.(*Capability)
			return c, err
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	repo := gittest.Remote(t, gittest.Files("README", "boards/main/main.kicad_pcb", "boards/io/io.kicad_pcb"))
	if _, err := srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "eda", Repo: repo}); err != nil {
		t.Fatal(err)
	}
	if relay {
		// No relay syncs the cache, so the test fills it.
		cache, err := workspace.EnsureCache(t.Context(), gitx.Git{}, filepath.Join(state, "projects", "app"))
		if err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, cache, "fetch", "--quiet", repo, "refs/heads/*:refs/heads/*")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := storecap.Open(&cfg).Put("app", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	return &env{cfg: cfg, srv: srv, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}, cap: capability, fake: fake}
}

// startRunner starts a runner with the fakes of systemd-run and systemctl. It gives the socket and the folder of
// the fakes' records.
func startRunner(t *testing.T, state string) (string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rn") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	fake := filepath.Join(dir, "fake")
	if err := os.MkdirAll(fake, 0o700); err != nil {
		t.Fatal(err)
	}
	run := runnertest.Link(t, fake, "systemd-run")
	ctl := runnertest.Link(t, fake, "systemctl")
	rc := runner.Config{
		Socket: filepath.Join(dir, "r.sock"), StateDir: state, Group: "switchboard", SystemdRun: run, Systemctl: ctl,
		Kinds: map[string]runner.Kind{"eda": {User: "switchboard-server", Server: runner.Command{
			Command: []string{os.Args[0]}, Env: map[string]string{testmcp.EnvVar: "serve"},
		}}},
	}
	l, err := runner.Listen(context.Background(), rc, os.Getuid(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = runner.NewServer(rc, slog.New(slog.DiscardHandler)).Serve(l) }()
	return rc.Socket, fake
}

// open starts a bound session.
func (e *env) open() string {
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	return sid
}

func (e *env) list(sid string) map[string]map[string]any {
	var out struct {
		Units []map[string]any `json:"units"`
	}
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "list_units", `{}`)), &out); err != nil {
		e.mcp.T.Fatal(err)
	}
	m := map[string]map[string]any{}
	for _, u := range out.Units {
		m[u["id"].(string)] = u
	}
	return m
}

func (e *env) refused(sid, tool, args, want string) {
	e.mcp.T.Helper()
	out, isErr := e.mcp.Call("app", sid, tool, args)
	if !isErr || !strings.Contains(out, want) {
		e.mcp.T.Errorf("%s %s = %q, %v; want an error with %q", tool, args, out, isErr, want)
	}
}

func TestClaimOnTouch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	units := e.list(a)
	if len(units) != 3 || units["board:main"]["state"] != "free" || units["sample:fw.bin"]["paths"].([]any)[0] != "notes/c3bf47ea/" {
		t.Fatalf("units = %v", units)
	}
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	if got := e.list(a)["board:main"]; got["state"] != "yours" || !strings.HasPrefix(got["branch"].(string), "agent/") {
		t.Errorf("after the touch = %v", got)
	}
	if got := e.list(b)["board:main"]["state"]; got != "held" {
		t.Errorf("for another session = %v", got)
	}
	e.refused(b, "write", `{"path":"boards/main/b.txt"}`, "board:main is held by branch agent/")
	e.refused(b, "write", `{"path":"boards/main/b.txt"}`, "Free units: board:io, sample:fw.bin.")
	e.mcp.OK("app", b, "write", `{"path":"README","content":"free"}`)
	e.refused(b, "write", `{"path":"../x"}`, "outside the workspace")
	e.refused(b, "write", `{"path":"/etc/passwd"}`, "outside the workspace")
	e.refused(a, "write", `{"path":"boards/io/a.txt"}`, "holds 1 units, the most it may")
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"again"}`)

	var who testmcp.Whoami
	if err := json.Unmarshal([]byte(e.mcp.OK("app", b, "whoami", `{}`)), &who); err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", b, "write", `{"path":"`+filepath.Join(who.Dir, "boards/io/b.txt")+`","content":"x"}`)
	if got := e.list(b)["board:io"]["state"]; got != "yours" {
		t.Errorf("an absolute path in the workspace claims too: %v", got)
	}
	if st := e.mcp.Status("app", b, Name); !slices.Equal(toStrings(st["held"]), []string{"board:io"}) || st["maxPerSession"] != float64(1) {
		t.Errorf("status = %v", st)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestOtherClaimKinds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	e.mcp.OK("app", a, "echo", `{"target":{"sample":"/somewhere/samples/fw.bin"}}`)
	if got := e.list(a)["sample:fw.bin"]["state"]; got != "yours" {
		t.Errorf("sample = %v", got)
	}
	b := e.open()
	e.mcp.OK("app", b, "echo", `{"target":{"sample":"other.bin"}}`)
	e.mcp.OK("app", b, "echo", `{"target":"flat"}`)
	e.mcp.OK("app", b, "echo", `{}`)
	e.refused(b, "slow", `{"unit":"board:none"}`, "board:none is not a unit")
	e.refused(b, "slow", `{"unit":"sample:fw.bin"}`, "is held by branch")
}

func TestReadOnlyFailsClosed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	e.refused(a, "notify", `{}`, "notify may change files, so it needs a unit")
	e.mcp.OK("app", a, "whoami", `{}`)
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:io"}`)
	e.mcp.OK("app", a, "notify", `{}`)
}

func TestClaimAndRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	e.refused(a, "claim_unit", `{}`, "unit is empty")
	e.refused(a, "claim_unit", `{"unit":1}`, "arguments")
	e.refused(a, "claim_unit", `{"unit":"board:none"}`, "not a unit of this project")
	if out := e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`); !strings.Contains(out, "You hold board:main") {
		t.Errorf("claim = %s", out)
	}
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`)
	e.refused(b, "claim_unit", `{"unit":"board:main"}`, "is held by branch")
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	e.refused(b, "release_unit", `{"unit":"board:main"}`, "does not hold board:main")
	e.refused(b, "release_unit", `{}`, "unit is empty")
	out := e.mcp.OK("app", a, "release_unit", `{"unit":"board:main"}`)
	if !strings.HasPrefix(out, "Saved ") || !strings.HasSuffix(out, "Released board:main.") {
		t.Errorf("release = %s", out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := e.srv.WaitEvent(ctx, 0, func(ev gateway.Event) bool { return ev.Type == EventReleased && ev.Detail == "board:main" }); err != nil {
		t.Error(err)
	}
	e.mcp.OK("app", b, "claim_unit", `{"unit":"board:main"}`)
	e.mcp.OK("app", b, "release_unit", `{"unit":"board:main"}`)
	if out := e.mcp.OK("app", b, "claim_unit", `{"unit":"board:io"}`); out == "" {
		t.Error("claim after a release")
	}
	if out := e.mcp.OK("app", b, "release_unit", `{"unit":"board:io"}`); out != "Nothing to save. Released board:io." {
		t.Errorf("release without changes = %q", out)
	}
}

func TestAReadOnlySessionReleasesWithoutASave(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "workspace_checkout", `{"branch":"main","readonly":true}`)
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.mcp.OK("app", sid, "claim_unit", `{"unit":"board:io"}`)
	if out := e.mcp.OK("app", sid, "release_unit", `{"unit":"board:io"}`); out != "Nothing to save. Released board:io." {
		t.Errorf("release = %q", out)
	}
}

func TestEndReleasesTheUnits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`)
	e.mcp.End("app", a)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := e.srv.WaitEvent(ctx, 0, func(ev gateway.Event) bool { return ev.Type == gateway.EventSessionEnd && ev.Session == a }); err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", b, "claim_unit", `{"unit":"board:main"}`)
}

func TestPolicyDeniesOtherUnits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`)
	branch := e.mcp.Status("app", a, "workspace")["branch"].(string)
	p := gateway.Project{Name: "app", Kind: "eda", BaseBranch: "main"}
	pol := gate.Policy{AllPaths: true}
	if err := e.cap.Policy(t.Context(), p, branch, &pol); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pol.DeniedPaths, []string{"boards/io/", "notes/c3bf47ea/", units.PlanFile}) {
		t.Errorf("denied for the holder = %v", pol.DeniedPaths)
	}
	pol = gate.Policy{}
	if err := e.cap.Policy(t.Context(), p, "agent/other", &pol); err != nil || len(pol.DeniedPaths) != 4 {
		t.Errorf("denied for another branch = %v, %v", pol.DeniedPaths, err)
	}
}

// denied gives the paths that the gate policy of branch denies.
func (e *env) denied(branch string) []string {
	pol := gate.Policy{AllPaths: true}
	if err := e.cap.Policy(e.mcp.T.Context(), gateway.Project{Name: "app", Kind: "eda", BaseBranch: "main"}, branch, &pol); err != nil {
		e.mcp.T.Error(err)
	}
	return pol.DeniedPaths
}

// With the relay, release_unit keeps the claim until the relay reports on the saved commit. The relay asks for the
// policy during the push, and the policy must still give the unit's paths to the branch.
func TestReleaseWaitsForThePush(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, true, false)
	sid := e.mcp.Open("app", "?branch=agent/holder")
	e.mcp.OK("app", sid, "claim_unit", `{"unit":"board:main"}`)
	e.mcp.OK("app", sid, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	release := func() (string, bool) { return e.mcp.Call("app", sid, "release_unit", `{"unit":"board:main"}`) }
	type result struct {
		out   string
		isErr bool
	}
	report := func(typ string) result {
		seq := e.srv.LastEvent()
		done := make(chan result, 1)
		go func() {
			out, isErr := release()
			done <- result{out, isErr}
		}()
		updated := make(chan gateway.Event, 1)
		go func() {
			if ev, err := e.srv.WaitEvent(ctx, seq, func(ev gateway.Event) bool { return ev.Type == gateway.EventBranchUpdated }); err == nil {
				updated <- ev
			}
		}()
		var ev gateway.Event
		select {
		case r := <-done:
			t.Fatalf("the release ended before its save reached the cache: %v", r)
		case ev = <-updated:
		}
		// The relay asks for the policy now. The branch still holds the unit.
		if denied := e.denied("agent/holder"); slices.Contains(denied, "boards/main/") { //nolint:contextcheck // Policy is a hook of the relay API, with no context.
			t.Errorf("policy during the push denies %v", denied)
		}
		if err := e.srv.Report(ctx, relayapi.Report{Type: typ, Project: "app", Branch: "agent/holder", Commit: ev.Commit, Detail: "too big"}); err != nil {
			t.Error(err)
		}
		return <-done
	}
	if r := report(relayapi.ReportRefused); !r.isErr || !strings.Contains(r.out, "you still hold board:main") || !strings.Contains(r.out, "too big") {
		t.Errorf("release after a refusal = %v", r)
	}
	if got := e.list(sid)["board:main"]["state"]; got != "yours" {
		t.Errorf("after a refused push the unit is %v", got)
	}
	e.mcp.OK("app", sid, "write", `{"path":"boards/main/b.txt","content":"y"}`)
	if r := report(relayapi.ReportPushed); r.isErr || !strings.HasPrefix(r.out, "Saved ") || !strings.HasSuffix(r.out, ". Pushed. Released board:main.") {
		t.Errorf("release after the push = %v", r)
	}
}

func TestBreak(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`)
	if _, err := e.cap.m.Break(t.Context(), "app", "board:io", a); !errors.Is(err, ErrNotHeld) {
		t.Errorf("break of a free unit = %v", err)
	}
	if _, err := e.cap.m.Break(t.Context(), "app", "board:main", b); !errors.Is(err, ErrHolderChanged) {
		t.Errorf("break with the wrong holder = %v", err)
	}
	c, err := e.cap.m.Break(t.Context(), "app", "board:main", a)
	if err != nil || c.Session != a {
		t.Fatalf("break = %+v, %v", c, err)
	}
	if got := e.list(a)["board:main"]["state"]; got != "broken" {
		t.Errorf("for the old holder = %v", got)
	}
	e.refused(a, "write", `{"path":"boards/main/x"}`, "the owner took board:main from this session")
	e.mcp.OK("app", b, "claim_unit", `{"unit":"board:main"}`)
	claims, err := e.cap.m.Claims(t.Context(), "app")
	if err != nil || len(claims) != 1 || claims[0].Session != b {
		t.Errorf("claims = %+v, %v", claims, err)
	}
}

func TestNoCacheYet(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if Open(&e.cfg, e.srv.State()) != e.cap.m {
		t.Error("a second Open of the same state folder must give the same manager")
	}
	list, err := e.cap.m.Units(t.Context(), gateway.Project{Name: "app", Kind: "eda", BaseBranch: "main"})
	if err != nil || len(list) != 1 || list[0].ID != "sample:fw.bin" {
		t.Errorf("units before any session = %+v, %v", list, err)
	}
	if list, err := e.cap.m.Units(t.Context(), gateway.Project{Name: "x", Kind: "none"}); list != nil || err != nil {
		t.Errorf("a kind without units = %v, %v", list, err)
	}
	e.open()
	if list, err := e.cap.m.Units(t.Context(), gateway.Project{Name: "app", Kind: "eda", BaseBranch: "other"}); err != nil || len(list) != 1 {
		t.Errorf("a base branch that does not exist = %+v, %v", list, err)
	}
}

// manager makes a Manager of its own for a state folder, as after a gateway start.
func manager(e *env, now time.Time) *Manager {
	m := newManager(&e.cfg, e.srv.State())
	m.Now = func() time.Time { return now }
	return m
}

func TestAStartParksTheClaims(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:main"}`)
	start := time.Now().Add(time.Hour)
	claims, err := manager(e, start).Claims(t.Context(), "app")
	if err != nil || len(claims) != 1 || !claims[0].Parked.Equal(start.UTC()) {
		t.Fatalf("claims after a start = %+v, %v", claims, err)
	}
	claims, err = manager(e, start.Add(ParkedFor)).Claims(t.Context(), "app")
	if err != nil || len(claims) != 0 {
		t.Errorf("claims a day later = %+v, %v", claims, err)
	}
}

func TestABrokenClaimsFile(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	path := filepath.Join(e.cfg.StateDir, "projects", "app", "claims.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]string{
		"{": "unexpected EOF", `{"version":2,"claims":[]}`: "version 2 is not known", `{"version":1,"x":1}`: "unknown field",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := manager(e, time.Now()).Claims(t.Context(), "app"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v", body, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := manager(e, time.Now()).Claims(t.Context(), "app"); err == nil {
		t.Error("a folder is no claims file")
	}
}
