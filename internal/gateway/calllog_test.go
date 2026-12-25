package gateway

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/calllog"
)

// callLine is the line of one call in the log.
type callLine struct {
	Msg           string  `json:"msg"`
	Actor         string  `json:"actor"`
	User          string  `json:"user"`
	Project       string  `json:"project"`
	Session       string  `json:"session"`
	Tool          string  `json:"tool"`
	Result        string  `json:"result"`
	Detail        string  `json:"detail"`
	Seconds       float64 `json:"seconds"`
	Size          int     `json:"size"`
	Arguments     *string `json:"arguments"`
	ArgumentsSize int     `json:"argumentsSize"`
}

// callLogEnv is an env whose log the test reads, with a callLog setting.
func callLogEnv(t *testing.T, mode calllog.Mode, change func(*Config)) (*env, *lockedLog) {
	t.Helper()
	log := &lockedLog{}
	return newEnv(t, func(c *Config, o *Options) {
		if mode != "" {
			c.CallLog = mode
		}
		if change != nil {
			change(c)
		}
		o.Log = slog.New(slog.NewJSONHandler(log, nil))
	}), log
}

// callLines gives the lines of the calls in a log.
func callLines(t *testing.T, log *lockedLog) []callLine {
	t.Helper()
	var out []callLine
	for line := range strings.Lines(log.String()) {
		var l callLine
		must(t, json.Unmarshal([]byte(line), &l))
		if l.Msg == "tool call" {
			out = append(out, l)
		}
	}
	return out
}

// oneCallLine gives the only call line of a log.
func oneCallLine(t *testing.T, log *lockedLog) callLine {
	t.Helper()
	lines := callLines(t, log)
	if len(lines) != 1 {
		t.Fatalf("%d call lines, want 1: %+v", len(lines), lines)
	}
	return lines[0]
}

func TestTheCallLogNamesTheCallerTheToolAndItsArguments(t *testing.T) {
	t.Parallel()
	e, log := callLogEnv(t, "", func(c *Config) { c.TrustedProxies = []string{"127.0.0.1"} })
	must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"board"}}))
	edge := []string{HeaderScope, "board", HeaderAgentUser, "user-1"}
	sid := e.do(http.MethodPost, "", initBody, edge...).header.Get(HeaderSession)

	r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`, edge...)

	got := oneCallLine(t, log)
	args := got.Arguments
	got.Arguments = nil
	want := callLine{
		Msg: "tool call", Actor: "scope:board", User: "user-1", Project: "p", Session: sid, Tool: "echo", Result: "ok",
		Size: len(r.msgs[0].Result), ArgumentsSize: len(`{"text":"hi"}`),
	}
	if got != want || args == nil || *args != `{"text":"hi"}` {
		t.Errorf("line = %+v with arguments %v, want %+v", got, args, want)
	}
}

func TestTheCallLogHasTheTimeOfACall(t *testing.T) {
	t.Parallel()
	e, log := callLogEnv(t, "", nil)
	sid := e.open()
	e.tool(sid, "whoami")
	got := e.slowCall(t, sid)

	e.clock.Add(1500 * time.Millisecond)
	e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow-1"}}`)
	receive(t, got)

	lines := callLines(t, log)
	if len(lines) != 2 || lines[1].Tool != "slow" || lines[1].Seconds != 1.5 || lines[1].Result != "failed" ||
		!strings.Contains(lines[1].Detail, "client cancelled") {
		t.Errorf("lines = %+v, want the cancelled call with 1.5 seconds", lines)
	}
}

func TestTheCallLogHasACallThatIsRefused(t *testing.T) {
	t.Parallel()
	e, log := callLogEnv(t, "", func(c *Config) {
		editKind(c, func(k *Kind) { k.Tools = &ToolFilter{Deny: []string{"echo"}} })
	})

	e.tool(e.open(), "echo")

	if got := oneCallLine(t, log); got.Tool != "echo" || got.Result != "failed" || !strings.Contains(got.Detail, "unknown tool") {
		t.Errorf("line = %+v, want the refused call of echo", got)
	}
}

// An agent chooses the arguments: they make one line of a bounded size, and no line of their own.
func TestTheCallLogBoundsTheArguments(t *testing.T) {
	t.Parallel()
	e, log := callLogEnv(t, "", nil)
	args := "{\"text\":\n\"" + strings.Repeat("a", 3*maxArgs) + "\"}"

	e.call(e.open(), "tools/call", `{"name":"echo","arguments":`+args+`}`)

	got := oneCallLine(t, log)
	if got.Arguments == nil || len(*got.Arguments) != maxArgs || strings.Contains(*got.Arguments, "\n") || got.ArgumentsSize != len(args) {
		t.Errorf("line = %+v, want %d bytes of arguments on one line, and their whole size %d", got, maxArgs, len(args))
	}
}

func TestTheCallLogWithoutArguments(t *testing.T) {
	t.Parallel()
	e, log := callLogEnv(t, calllog.NoArguments, nil)

	e.call(e.open(), "tools/call", `{"name":"echo","arguments":{"text":"private"}}`)

	if got := oneCallLine(t, log); got.Tool != "echo" || got.Arguments != nil || got.ArgumentsSize != 0 {
		t.Errorf("line = %+v, want the call without its arguments", got)
	}
	if strings.Contains(log.String(), "private") {
		t.Error("the log holds the arguments")
	}
}

func TestTheCallLogCanBeOff(t *testing.T) {
	t.Parallel()
	e, log := callLogEnv(t, calllog.Off, nil)

	e.tool(e.open(), "whoami")

	if got := callLines(t, log); len(got) != 0 {
		t.Errorf("lines = %+v, want none", got)
	}
}
