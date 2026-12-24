package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/sidecar"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// sidecarConfig is the test kind "p" with the sidecar "my-engine", a fake in sidecarMode.
func sidecarConfig(tb testing.TB, sidecarMode string) Config {
	tb.Helper()
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":` + quote(shortDir(tb)) + `,
		"kinds":{"p":{"capabilities":["sidecars"],"stopGrace":"5s",
			"server":{"command":[` + quote(os.Args[0]) + `],"env":{"` + testmcp.EnvVar + `":"serve","SWITCHBOARD_ENGINE":"{sidecar.my-engine.socket}"}},
			"sidecars":{"my-engine":{"command":[` + quote(os.Args[0]) + `,"{session}"],
				"env":{"` + testmcp.EnvVar + `":"` + sidecarMode + `","` + testmcp.SocketVar + `":"{sidecar.my-engine.socket}"}}}}}}`))
	must(tb, err)
	return c
}

// shortDir is a temporary folder with a short path, as a socket path must be short. t.TempDir holds the test's name.
func shortDir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.MkdirTemp("", "sb") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	must(tb, err)
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func sidecarEnv(t *testing.T) *env {
	t.Helper()
	return newEnv(t, func(c *Config, _ *Options) { *c = sidecarConfig(t, testmcp.ModeSidecar) })
}

func TestSidecarStartsBeforeTheServerAndStopsWithTheSession(t *testing.T) {
	t.Parallel()
	e := sidecarEnv(t)
	sid := e.open()
	w := decode[testmcp.Whoami](t, e.tool(sid, "whoami"))
	sock := w.Env["SWITCHBOARD_ENGINE"]
	if sock != filepath.Join(e.cfg.StateDir, "sock", sid, "my-engine.sock") || w.Env["SWITCHBOARD_SIDECAR_MY_ENGINE"] != sock {
		t.Fatalf("env = %v", w.Env)
	}
	first := text(t, e.call(sid, "tools/call", `{"name":"dial","arguments":{"path":`+quote(sock)+`}}`))
	if !strings.HasPrefix(first, "sidecar ") {
		t.Fatalf("dial = %q", first)
	}
	var st Status
	must(t, json.Unmarshal([]byte(text(t, e.tool(sid, "workspace_status"))), &st))
	if len(st.Sidecars) != 1 || st.Sidecars[0].Name != "my-engine" || !st.Sidecars[0].Running {
		t.Fatalf("status sidecars = %+v", st.Sidecars)
	}

	// A restart starts a new sidecar too.
	text(t, e.tool(sid, "workspace_restart"))
	if again := text(t, e.call(sid, "tools/call", `{"name":"dial","arguments":{"path":`+quote(sock)+`}}`)); again == first {
		t.Fatalf("the sidecar did not restart: %q", again)
	}

	e.do("DELETE", sid, "")
	waitFor(t, "the socket folder to go", func() bool {
		_, err := os.Stat(filepath.Dir(sock))
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestSidecarThatDiedStartsAgainWithTheServer(t *testing.T) {
	t.Parallel()
	e := sidecarEnv(t)
	sid := e.open()
	e.tool(sid, "whoami")
	s := e.srv.session(sid)
	group := locked(&s.mu, func() *sidecar.Group { return s.sidecars })
	if group == nil {
		t.Fatal("no sidecars")
	}
	// Kill the sidecar, then the server: the next start finds a dead sidecar and starts a new one.
	group.Stop(0)
	e.tool(sid, "exit")
	waitFor(t, "the session to break", func() bool { return s.State() == StateBroken })
	text(t, e.tool(sid, "workspace_restart"))
	e.tool(sid, "whoami")
	if st := s.sidecarStatus(); len(st) != 1 || !st[0].Running {
		t.Fatalf("status = %+v", st)
	}
}

func TestSidecarThatCannotStartFailsTheCall(t *testing.T) {
	t.Parallel()
	cfg := sidecarConfig(t, testmcp.ModeSidecar)
	e := newEnv(t, func(c *Config, _ *Options) { *c = cfg })
	// After the probe, the sidecar's command is gone, so it cannot start.
	k := e.srv.kinds["p"]
	sc := k.Sidecars["my-engine"]
	sc.Command = []string{filepath.Join(t.TempDir(), "missing")}
	k.Sidecars["my-engine"] = sc
	sid := e.open()
	if m := e.tool(sid, "whoami"); m.Error == nil || !strings.Contains(m.Error.Message, "sidecar my-engine") {
		t.Fatalf("whoami = %+v", m)
	}
	if st := e.srv.session(sid).sidecarStatus(); len(st) != 0 {
		t.Fatalf("status = %+v", st)
	}
}

func TestProbeFailsWhenASidecarFails(t *testing.T) {
	t.Parallel()
	cfg := sidecarConfig(t, testmcp.ModeServe) // an MCP server, not a sidecar: it never listens
	sc := cfg.Kinds["p"].Sidecars["my-engine"]
	sc.StartTimeout = conf.Duration(1)
	cfg.Kinds["p"].Sidecars["my-engine"] = sc
	srv := mustNew(t, cfg, Options{})
	t.Cleanup(srv.Shutdown)
	if err := srv.Probe(context.Background()); err == nil || !strings.Contains(err.Error(), "probe p: sidecar my-engine") {
		t.Fatalf("probe = %v", err)
	}
}

func TestSidecarConfig(t *testing.T) {
	t.Parallel()
	base := func(caps, sidecars string) string {
		return `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":` + caps + `,"server":{"command":["/bin/x"]}` + sidecars + `}}}`
	}
	c, err := ParseConfig([]byte(base(`["sidecars"]`, `,"sidecars":{"e":{"command":["/bin/e"]}}`)))
	must(t, err)
	if sc := c.Kinds["p"].Sidecars["e"]; sc.Ready != "socket" || sc.StartTimeout != conf.Duration(runner.DefaultSidecarStartTimeout) {
		t.Fatalf("defaults = %+v", sc)
	}
	long := `{"listen":"x","stateDir":"/` + strings.Repeat("d", 80) + `","kinds":{"p":{"capabilities":["sidecars"],"server":{"command":["/bin/x"]},"sidecars":{"e":{"command":["/bin/e"]}}}}}`
	for cfg, want := range map[string]string{
		base(`["sidecars"]`, ``):                                                              "needs at least one sidecar",
		base(`[]`, `,"sidecars":{"e":{"command":["/bin/e"]}}`):                                "the sidecars capability is not",
		base(`["sidecars"]`, `,"sidecars":{"E!":{"command":["/bin/e"]}}`):                     `sidecar "E!"`,
		base(`["sidecars"]`, `,"sidecars":{"e":{"command":["e"]}}`):                           "absolute path",
		base(`["sidecars"]`, `,"sidecars":{"e":{"command":["/bin/e"],"ready":"now"}}`):        `ready "now"`,
		base(`["sidecars"]`, `,"sidecars":{"e":{"command":["/bin/e"],"startTimeout":"-1s"}}`): "below zero",
		long: "use a shorter stateDir",
	} {
		if _, err := ParseConfig([]byte(cfg)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", cfg, err, want)
		}
	}
}
