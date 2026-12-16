package gateway

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// withRunner gives the gateway a runner that runs the fakes of systemd-run and systemctl. It gives the folder of
// the fakes' records.
func withRunner(t *testing.T, c *Config) string {
	t.Helper()
	dir := shortDir(t)
	fake := filepath.Join(dir, "fake")
	must(t, os.MkdirAll(fake, 0o700))
	run, err := runnertest.Script(dir, "systemd-run", fake)
	must(t, err)
	ctl, err := runnertest.Script(dir, "systemctl", fake)
	must(t, err)
	rc := runner.Config{
		Socket: filepath.Join(dir, "r.sock"), StateDir: c.StateDir, Group: "switchboard", SystemdRun: run, Systemctl: ctl,
		Kinds: map[string]runner.Kind{"p": {User: "switchboard-server"}},
	}
	l, err := runner.Listen(context.Background(), rc, nil)
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = runner.NewServer(rc, slog.New(slog.DiscardHandler)).Serve(l) }()
	c.Runner = &RunnerClient{Socket: rc.Socket}
	return fake
}

func TestRunnerStartsTheProbeAndEachSession(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, _ *Options) {
		c.StateDir = shortDir(t)
		fake = withRunner(t, c)
	})
	if _, err := os.Stat(filepath.Join(fake, "switchboard-probe-p.service.args")); err != nil {
		t.Fatalf("the probe did not go through the runner: %v", err)
	}
	sid := e.open()
	w := decode[testmcp.Whoami](t, e.tool(sid, "whoami"))
	if w.Dir != e.srv.session(sid).Workdir() || w.Env["SWITCHBOARD_SESSION"] != sid {
		t.Fatalf("whoami = %+v", w)
	}
	args, err := os.ReadFile(filepath.Join(fake, "switchboard-"+strings.ToLower(sid)+".service.args")) //nolint:gosec // G304: a test folder.
	must(t, err)
	if !strings.Contains(string(args), "--property=BindPaths="+e.srv.session(sid).Dir()) {
		t.Fatalf("args = %s", args)
	}
	// A restart stops the unit through the runner and starts a new one.
	text(t, e.tool(sid, "workspace_restart"))
	if w2 := decode[testmcp.Whoami](t, e.tool(sid, "whoami")); w2.Inits != 1 {
		t.Fatalf("after restart = %+v", w2)
	}
	e.do("DELETE", sid, "")
	waitFor(t, "the session to end", func() bool { return e.srv.session(sid) == nil })
}

func TestRunnerConfig(t *testing.T) {
	t.Parallel()
	if _, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","runner":{"socket":"r.sock"},"kinds":{"p":{"server":{"command":["/bin/x"]}}}}`)); err == nil || !strings.Contains(err.Error(), "absolute socket") {
		t.Errorf("relative socket: %v", err)
	}
	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","runner":{"socket":"/r.sock"},"kinds":{"p":{"capabilities":["sidecars"],"server":{"command":["/bin/x"]},"sidecars":{"e":{"command":["/bin/e"]}}}}}`))
	if err == nil || !strings.Contains(err.Error(), "do not work with the runner") {
		t.Errorf("sidecars with the runner: %v", err)
	}
}
