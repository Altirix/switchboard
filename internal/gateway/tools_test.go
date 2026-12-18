package gateway

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// withTools gives the test kind "p" a tool filter.
func withTools(f ToolFilter) func(*Config, *Options) {
	return func(c *Config, _ *Options) { editKind(c, func(k *Kind) { k.Tools = &f }) }
}

// allNames walks every page of tools/list and gives the names, sorted.
func (e *env) allNames(t *testing.T, sid string) []string {
	t.Helper()
	var names []string
	params := `{}`
	for range 20 {
		m := e.call(sid, "tools/list", params)
		names = append(names, toolNames(t, m)...)
		var page struct {
			NextCursor string `json:"nextCursor"`
		}
		must(t, json.Unmarshal(m.Result, &page))
		if page.NextCursor == "" {
			slices.Sort(names)
			return names
		}
		params = `{"cursor":` + quote(page.NextCursor) + `}`
	}
	t.Fatal("tools/list did not end")
	return nil
}

func TestToolFilterDecidesWhichServerToolsAClientSees(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		filter ToolFilter
		bind   bool
		want   []string
	}{
		{"an allow list before the server starts", ToolFilter{Allow: []string{"echo", "whoami"}}, false, []string{"echo", "whoami", "workspace_restart", "workspace_status"}},
		{"an allow list from the running server", ToolFilter{Allow: []string{"echo", "whoami"}}, true, []string{"echo", "whoami", "workspace_restart", "workspace_status"}},
		{"a deny list before the server starts", ToolFilter{Deny: []string{"exit", "write", "dial", "check", "grow", "ask", "slow", "notify"}}, false, []string{"echo", "whoami", "workspace_restart", "workspace_status"}},
		{"a deny list from the running server", ToolFilter{Deny: []string{"exit", "write", "dial", "check", "grow", "ask", "slow", "notify"}}, true, []string{"echo", "whoami", "workspace_restart", "workspace_status"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, withTools(tc.filter))
			sid := e.open()
			if tc.bind {
				text(t, e.tool(sid, "echo"))
			}

			got := e.allNames(t, sid)

			if !slices.Equal(got, tc.want) {
				t.Errorf("tools = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestToolFilterAppliesToEachPageOfTheServer(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		c.Kinds["p"].Server.Env[testmcp.EnvVar] = testmcp.ModePaged
		withTools(ToolFilter{Deny: []string{"echo", "exit", "check"}})(c, o)
	})
	sid := e.open()
	text(t, e.tool(sid, "whoami"))

	got := e.allNames(t, sid)

	want := []string{"ask", "dial", "grow", "notify", "slow", "whoami", "workspace_restart", "workspace_status", "write"}
	if !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v", got, want)
	}
}

func TestToolFilterAppliesAfterTheServerChangesItsList(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withTools(ToolFilter{Deny: []string{"secret"}}))
	sid := e.open()
	text(t, e.call(sid, "tools/call", `{"name":"grow","arguments":{"name":"secret"}}`))
	text(t, e.call(sid, "tools/call", `{"name":"grow","arguments":{"name":"open"}}`))

	got := e.allNames(t, sid)

	if !slices.Contains(got, "open") || slices.Contains(got, "secret") {
		t.Errorf("tools after list_changed = %v, want open and not secret", got)
	}
	if m := e.call(sid, "tools/call", `{"name":"secret","arguments":{}}`); m.Error == nil || m.Error.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("call of the denied new tool = %+v", m)
	}
}

func TestCallOfAToolOutsideTheFilterIsRefusedBeforeTheServer(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withTools(ToolFilter{Allow: []string{"echo"}}))
	sid := e.open()

	m := e.tool(sid, "exit")

	if m.Error == nil || m.Error.Code != jsonrpc.CodeInvalidParams || !strings.Contains(m.Error.Message, "unknown tool") {
		t.Fatalf("call = %+v", m)
	}
	if st := e.srv.session(sid).State(); st != StateNew {
		t.Errorf("the refused call started the server: state %s", st)
	}
}

func TestToolFilterDoesNotHideTheGatewaysTools(t *testing.T) {
	t.Parallel()
	e := newEnv(t, withTools(ToolFilter{Allow: []string{"echo"}}))
	sid := e.open()

	st := decode[Status](t, e.tool(sid, "workspace_status"))

	if st.Session != sid {
		t.Errorf("workspace_status = %+v", st)
	}
}

func TestToolFilterConfigIsChecked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tools, want string
	}{
		{"both lists", `{"allow":["a"],"deny":["b"]}`, "not both"},
		{"no list", `{}`, "give a list"},
		{"an empty allow list", `{"allow":[]}`, "give a list"},
		{"an empty name", `{"deny":["a",""]}`, "is empty"},
		{"a name twice", `{"allow":["a","b","a"]}`, `"a" is in the list twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"p":{"server":{"command":["/bin/x"]},"tools":` + tc.tools + `}}}`))

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestToolFilterCannotNameAToolOfTheGateway(t *testing.T) {
	t.Parallel()
	c := testConfig(t)
	editKind(&c, func(k *Kind) { k.Tools = &ToolFilter{Deny: []string{"workspace_restart"}} })

	_, err := New(c, Options{})

	if err == nil || !strings.Contains(err.Error(), "workspace_restart") {
		t.Errorf("New = %v", err)
	}
}

func TestProbeWarnsOfAFilterNameThatTheServerDoesNotList(t *testing.T) {
	t.Parallel()
	var log lockedLog

	e := newEnv(t, func(c *Config, o *Options) {
		withTools(ToolFilter{Allow: []string{"echo", "ecoh"}})(c, o)
		o.Log = slog.New(slog.NewTextHandler(&log, nil))
	})

	if !strings.Contains(log.String(), "tools=ecoh\n") {
		t.Errorf("log = %s", log.String())
	}
	if got := e.allNames(t, e.open()); !slices.Equal(got, []string{"echo", "workspace_restart", "workspace_status"}) {
		t.Errorf("tools = %v", got)
	}
}

func TestProbeDoesNotWarnWhenTheServerListsEachFilterName(t *testing.T) {
	t.Parallel()
	var log lockedLog

	newEnv(t, func(c *Config, o *Options) {
		withTools(ToolFilter{Deny: []string{"exit", "write"}})(c, o)
		o.Log = slog.New(slog.NewTextHandler(&log, nil))
	})

	if strings.Contains(log.String(), "does not list tools") {
		t.Errorf("log = %s", log.String())
	}
}
