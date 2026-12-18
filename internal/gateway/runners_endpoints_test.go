package gateway

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// withRunnerEndpoint gives the runner's kind "p" an endpoint "cli" with a server of its own: the test server with
// SWITCHBOARD_EXTRA set to "cli", so a test sees which server runs.
func withRunnerEndpoint(rc remote.Config) remote.Config {
	k := rc.Kinds["p"]
	k.Endpoints = map[string]remote.Endpoint{"cli": {Server: remote.Command{
		Command: []string{os.Args[0]}, Env: map[string]string{testmcp.EnvVar: testmcp.ModeServe, "SWITCHBOARD_EXTRA": "cli"},
	}}}
	rc.Kinds["p"] = k
	return rc
}

func TestEndpointOfARemoteKindRunsItsOwnServerOnTheRunner(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, `{"stopGrace":"5s","endpoints":{"cli":{}}}`)
	rc := withRunnerEndpoint(e.runnerConfig(t))
	startRunner(t, rc)
	cli := e.at("cli")
	sid := cli.openWhenReady(t)

	w := decode[testmcp.Whoami](t, cli.tool(sid, "whoami"))

	if w.Env["SWITCHBOARD_EXTRA"] != "cli" || w.Env["SWITCHBOARD_ENDPOINT"] != "cli" {
		t.Errorf("the endpoint's server env = %v", w.Env)
	}
	if !strings.HasPrefix(w.Dir, rc.StateDir) {
		t.Errorf("the endpoint's server runs in %s, not in the runner's folders %s", w.Dir, rc.StateDir)
	}
	start := e.srv.AuditTail(1, func(a AuditEntry) bool { return a.Action == "session.start" && a.Session == sid })
	if len(start) != 1 || start[0].Target != "cli, runner web" {
		t.Errorf("the audit of the start = %+v", start)
	}
	fake := strings.TrimSuffix(rc.SystemdRun, "/systemd-run")
	if _, err := os.Stat(fake + "/switchboard-probe-p_cli.service.args"); err != nil {
		t.Errorf("the endpoint's probe did not run on the runner: %v", err)
	}
}

func TestEndpointOfARemoteKindWithOnlyToolsRunsTheKindsServerOnTheRunner(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, `{"stopGrace":"5s","endpoints":{"ro":{"tools":{"allow":["whoami"]}}}}`)
	startRunner(t, e.runnerConfig(t))
	ro := e.at("ro")
	sid := ro.openWhenReady(t)

	names := ro.allNames(t, sid)
	w := decode[testmcp.Whoami](t, ro.tool(sid, "whoami"))

	if slices.Contains(names, "echo") || !slices.Contains(names, "whoami") {
		t.Errorf("endpoint tools = %v", names)
	}
	if w.Env["SWITCHBOARD_EXTRA"] == "cli" || w.Env["SWITCHBOARD_ENDPOINT"] != "" {
		t.Errorf("the endpoint must run the kind's server: %v", w.Env)
	}
}

func TestRunnerWithAServerForAnEndpointThatTheKindDoesNotHaveIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)

	startRunner(t, withRunnerEndpoint(e.runnerConfig(t)))

	waitFor(t, "the refusal", func() bool {
		return strings.Contains(e.srv.Runners()[0].Refused, `endpoint "cli"`)
	})
}

func TestRunnerWithoutTheServerOfAnEndpointThatHasNoToolsIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, `{"endpoints":{"cli":{}}}`)

	startRunner(t, e.runnerConfig(t))

	waitFor(t, "the refusal", func() bool {
		return strings.Contains(e.srv.Runners()[0].Refused, "endpoint cli has no tools here and no server on the runner")
	})
}
