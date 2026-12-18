package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/testmcp"
)

// withEndpoint gives the test kind "p" the endpoint "cli".
func withEndpoint(ep EndpointConfig) func(*Config, *Options) {
	return func(c *Config, _ *Options) {
		editKind(c, func(k *Kind) { k.Endpoints = map[string]EndpointConfig{"cli": ep} })
	}
}

// ownServer is the test server with the variable SWITCHBOARD_EXTRA set to "cli", so a test sees which server runs.
func ownServer(mode string) *ServerCommand {
	return &ServerCommand{Command: []string{os.Args[0]}, Env: map[string]string{testmcp.EnvVar: mode, "SWITCHBOARD_EXTRA": "cli"}}
}

// at gives the env with the address of the project's endpoint name, or of the project's own endpoint for "".
func (e *env) at(name string) *env {
	c := *e
	c.url = e.http.URL + "/p/mcp"
	if name != "" {
		c.url = e.http.URL + "/p/" + name + "/mcp"
	}
	return &c
}

func TestEndpointSessionRunsItsOwnServerInAWorkspaceOfItsOwn(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Server: ownServer(testmcp.ModeServe)}))
	main, cli := e.at(""), e.at("cli")
	mainSID, cliSID := main.open(), cli.open()

	mainWho := decode[testmcp.Whoami](t, main.tool(mainSID, "whoami"))
	cliWho := decode[testmcp.Whoami](t, cli.tool(cliSID, "whoami"))

	if cliWho.Env["SWITCHBOARD_EXTRA"] != "cli" || cliWho.Env["SWITCHBOARD_ENDPOINT"] != "cli" {
		t.Errorf("the endpoint's server env = %v", cliWho.Env)
	}
	if mainWho.Env["SWITCHBOARD_EXTRA"] != "x" || mainWho.Env["SWITCHBOARD_ENDPOINT"] != "" {
		t.Errorf("the project's own server env = %v", mainWho.Env)
	}
	if cliWho.Dir == mainWho.Dir || cliWho.Dir != filepath.Join(e.cfg.StateDir, "projects", "p", "sessions", cliSID, "work") {
		t.Errorf("work folders: endpoint %s, own %s", cliWho.Dir, mainWho.Dir)
	}
	if cliWho.Env["SWITCHBOARD_SAMPLES"] != mainWho.Env["SWITCHBOARD_SAMPLES"] {
		t.Errorf("samples: endpoint %s, own %s", cliWho.Env["SWITCHBOARD_SAMPLES"], mainWho.Env["SWITCHBOARD_SAMPLES"])
	}
}

func TestEndpointWithoutAServerRunsTheKindsServerWithItsOwnTools(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Tools: &ToolFilter{Allow: []string{"whoami"}}}))
	main, cli := e.at(""), e.at("cli")
	mainSID, cliSID := main.open(), cli.open()

	cliTools, mainTools := cli.allNames(t, cliSID), main.allNames(t, mainSID)

	if !slices.Equal(cliTools, []string{"whoami", "workspace_restart", "workspace_status"}) {
		t.Errorf("endpoint tools = %v", cliTools)
	}
	if !slices.Contains(mainTools, "echo") {
		t.Errorf("the endpoint's list changed the project's own tools: %v", mainTools)
	}
	if w := decode[testmcp.Whoami](t, cli.tool(cliSID, "whoami")); w.Env["SWITCHBOARD_EXTRA"] != "x" {
		t.Errorf("the endpoint must run the kind's server: %v", w.Env)
	}
}

func TestSessionIsKnownOnlyAtTheAddressItWasOpenedAt(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Tools: &ToolFilter{Deny: []string{"exit"}}}))
	main, cli := e.at(""), e.at("cli")
	mainSID, cliSID := main.open(), cli.open()

	atMain := main.do(http.MethodPost, cliSID, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	atCli := cli.do(http.MethodPost, mainSID, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	deleted := main.do(http.MethodDelete, cliSID, "")

	for name, r := range map[string]reply{"endpoint session at the own address": atMain, "own session at the endpoint": atCli, "delete at the own address": deleted} {
		if r.status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", name, r.status)
		}
	}
	if e.srv.session(cliSID) == nil {
		t.Error("a delete at the wrong address ended the session")
	}
}

func TestAddressWithoutAnEndpointIsNotFound(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Tools: &ToolFilter{Deny: []string{"exit"}}}))
	for _, path := range []string{"/p/nope/mcp", "/p//mcp", "/p/cli/x/mcp", "/nope/cli/mcp", "/p/cli"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			bad := *e
			bad.url = e.http.URL + path

			r := bad.do(http.MethodPost, "", initBody)

			if r.status != http.StatusNotFound {
				t.Errorf("status %d, want 404", r.status)
			}
		})
	}
}

func TestEndpointSessionsCountAgainstTheProjectsLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		withEndpoint(EndpointConfig{Tools: &ToolFilter{Deny: []string{"exit"}}})(c, o)
		editKind(c, func(k *Kind) { k.MaxSessions = 1 })
	})
	e.at("").open()

	r := e.at("cli").do(http.MethodPost, "", initBody)

	if r.status != http.StatusServiceUnavailable || len(r.msgs) != 1 || r.msgs[0].Error.Code != CodeSessionLimit {
		t.Errorf("second session = %d %s", r.status, r.body)
	}
}

func TestEndpointSessionShowsItsEndpoint(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Tools: &ToolFilter{Deny: []string{"exit"}}}))
	cli := e.at("cli")
	sid := cli.open()

	st := decode[Status](t, cli.tool(sid, "workspace_status"))
	listed := e.srv.Sessions("p")
	audit := e.srv.AuditTail(1, func(a AuditEntry) bool { return a.Action == "session.start" })

	if st.Endpoint != "cli" {
		t.Errorf("workspace_status endpoint = %q", st.Endpoint)
	}
	if len(listed) != 1 || listed[0].Endpoint != "cli" {
		t.Errorf("sessions = %+v", listed)
	}
	if len(audit) != 1 || audit[0].Target != "cli" {
		t.Errorf("audit = %+v", audit)
	}
}

func TestEndpointSessionStartsTheKindsSidecars(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		*c = sidecarConfig(t, testmcp.ModeSidecar)
		withEndpoint(EndpointConfig{Server: &ServerCommand{
			Command: []string{os.Args[0]}, Env: map[string]string{testmcp.EnvVar: "serve", "SWITCHBOARD_ENGINE": "{sidecar.my-engine.socket}"},
		}})(c, o)
	})
	cli := e.at("cli")
	sid := cli.open()
	sock := decode[testmcp.Whoami](t, cli.tool(sid, "whoami")).Env["SWITCHBOARD_ENGINE"]

	got := text(t, cli.call(sid, "tools/call", `{"name":"dial","arguments":{"path":`+quote(sock)+`}}`))

	if sock != filepath.Join(e.cfg.StateDir, "sock", sid, "my-engine.sock") || !strings.HasPrefix(got, "sidecar ") {
		t.Errorf("socket %s, dial = %q", sock, got)
	}
}

func TestProbeOfAnEndpointThatCannotStartStopsTheGateway(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	withEndpoint(EndpointConfig{Server: ownServer(testmcp.ModeBadInit)})(&c, nil)
	srv := mustNew(t, c, Options{})

	err := srv.Probe(t.Context())

	if err == nil || !strings.Contains(err.Error(), "probe p cli") {
		t.Errorf("Probe = %v", err)
	}
}

func TestEndpointAnswersInitializeFromItsOwnProbe(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Server: ownServer(testmcp.ModePaged)}))
	cliEndpoint := e.srv.kinds["p"].endpoints["cli"]
	probe := cliEndpoint.probed()
	probe.Instructions = "Use the command line."
	cliEndpoint.setProbe(probe)

	own := e.at("").do(http.MethodPost, "", initBody)
	cli := e.at("cli").do(http.MethodPost, "", initBody)

	if strings.Contains(string(own.msgs[0].Result), "command line") || !strings.Contains(string(cli.msgs[0].Result), "Use the command line.") {
		t.Errorf("own = %s, endpoint = %s", own.msgs[0].Result, cli.msgs[0].Result)
	}
}

func TestRecoveredSessionKeepsItsEndpoint(t *testing.T) {
	t.Parallel()
	f := &fakeCap{recoverErr: errors.New("no state")}
	e := newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) { k.Capabilities = []string{"workspace"}; k.Workspace = "scratch" })
		o.Capabilities = workspaceFactory(f, nil)
		withEndpoint(EndpointConfig{Tools: &ToolFilter{Deny: []string{"exit"}}})(c, o)
	})
	rec, err := json.Marshal(sessionRecord{ID: "S0099", Project: "p", Endpoint: "cli", Client: "old", Version: "2025-06-18"})
	must(t, err)
	e.sessionDir("p", "S0099", map[string]string{recordFile: string(rec)})

	_, err = e.srv.Recover()

	got := e.parked()
	if err != nil || len(got) != 1 || got[0].Endpoint != "cli" {
		t.Errorf("parked = %+v, %v", got, err)
	}
}

func TestEndpointSessionRecordNamesItsEndpoint(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Tools: &ToolFilter{Deny: []string{"exit"}}}))
	cli := e.at("cli")
	sid := cli.open()
	cli.tool(sid, "whoami")

	b, err := os.ReadFile(filepath.Join(e.srv.session(sid).PrivateDir(), recordFile))

	var rec sessionRecord
	if err == nil {
		err = json.Unmarshal(b, &rec)
	}
	if err != nil || rec.Endpoint != "cli" {
		t.Errorf("record %+v: %v", rec, err)
	}
}

func TestEndpointConfigIsChecked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, endpoints, want string
	}{
		{"a name with a capital", `{"Cli":{"tools":{"allow":["a"]}}}`, "use 1 to 32"},
		{"a name with a slash", `{"a/b":{"tools":{"allow":["a"]}}}`, "use 1 to 32"},
		{"a name of the gateway's paths", `{"mcp":{"tools":{"allow":["a"]}}}`, "kept for the gateway"},
		{"no server and no tools", `{"cli":{}}`, "give a server, tools, or both"},
		{"a relative command", `{"cli":{"server":{"command":["x"]}}}`, "absolute path"},
		{"no command", `{"cli":{"server":{}}}`, "absolute path"},
		{"a bad tool list", `{"cli":{"tools":{"allow":["a"],"deny":["b"]}}}`, "not both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"p":{"server":{"command":["/bin/x"]},"endpoints":` + tc.endpoints + `}}}`))

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestEndpointToolFilterCannotNameAToolOfTheGateway(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	withEndpoint(EndpointConfig{Tools: &ToolFilter{Allow: []string{"workspace_status"}}})(&c, nil)

	_, err := New(c, Options{})

	if err == nil || !strings.Contains(err.Error(), "endpoint cli") {
		t.Errorf("New = %v", err)
	}
}

func TestEndpointGetStreamCarriesItsServersNotifications(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withEndpoint(EndpointConfig{Server: ownServer(testmcp.ModeServe)}))
	cli := e.at("cli")
	sid := cli.open()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	status, _, lines := cli.stream(ctx, sid)

	text(t, cli.tool(sid, "notify"))

	if status != http.StatusOK || !strings.Contains(nextData(t, lines), "notifications/message") {
		t.Errorf("stream status %d", status)
	}
}

func TestRunnerStartsTheProbeAndTheSessionsOfAnEndpoint(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, o *Options) {
		c.StateDir = shortDir(t)
		withEndpoint(EndpointConfig{Server: ownServer(testmcp.ModeServe)})(c, o)
		fake = withRunner(t, c)
	})
	cli := e.at("cli")
	sid := cli.open()

	w := decode[testmcp.Whoami](t, cli.tool(sid, "whoami"))

	if _, err := os.Stat(filepath.Join(fake, "switchboard-probe-p_cli.service.args")); err != nil {
		t.Errorf("the endpoint's probe did not go through the runner: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fake, "switchboard-"+strings.ToLower(sid)+".service.args")); err != nil || w.Env["SWITCHBOARD_EXTRA"] != "cli" {
		t.Errorf("the endpoint's session did not go through the runner: %v, env %v", err, w.Env)
	}
}
