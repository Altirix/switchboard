package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// injectedTools are the tools that the gateway adds to every tools/list (docs/design.md, section 6.4). The others
// of that table come with the git relay, the sample store and the units.
var injectedTools = []json.RawMessage{
	json.RawMessage(`{"name":"workspace_status","description":"Show this session: its id, project, state and times. Call it when you are not sure which session or server you use.","inputSchema":{"type":"object","properties":{}}}`),
	json.RawMessage(`{"name":"workspace_restart","description":"Stop the server process of this session. The next tool call starts a new one in the same work directory. Call it when a tool says that the server process stopped. Open state in the old process is lost.","inputSchema":{"type":"object","properties":{}}}`),
}

func textResult(id json.RawMessage, text string, isError bool) jsonrpc.Message {
	return result(id, map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError})
}

// injectedCall handles a tools/call of an injected tool. It reports false for every other tool.
func (s *Session) injectedCall(_ context.Context, m jsonrpc.Message) (jsonrpc.Message, bool) {
	var p struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidParams, "tools/call params must be an object with a name"), true
	}
	switch p.Name {
	case "workspace_status":
		return s.status(m.ID), true
	case "workspace_restart":
		if err := s.restart(); err != nil {
			return textResult(m.ID, err.Error(), true), true
		}
		return textResult(m.ID, "The server process stopped. The next tool call starts a new one.", false), true
	default:
		return jsonrpc.Message{}, false
	}
}

// Status is what workspace_status returns, as JSON text.
type Status struct {
	Session         string    `json:"session"`
	Project         string    `json:"project"`
	Client          string    `json:"client"`
	State           State     `json:"state"`
	ProtocolVersion string    `json:"protocolVersion"`
	Created         time.Time `json:"created"`
	LastActive      time.Time `json:"lastActive"`
	IdleTimeout     string    `json:"idleTimeout"`
}

func (s *Session) status(id json.RawMessage) jsonrpc.Message {
	s.mu.Lock()
	st := Status{
		Session: s.id, Project: s.project.Name, Client: s.client, State: s.state, ProtocolVersion: s.version,
		Created: s.created.UTC(), LastActive: s.lastActive.UTC(), IdleTimeout: time.Duration(s.project.IdleTimeout).String(),
	}
	s.mu.Unlock()
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return jsonrpc.NewError(id, jsonrpc.CodeInternalError, err.Error())
	}
	return textResult(id, string(b), false)
}

// toolsList gives the server's tools and the injected tools. Before the session binds, the server's tools come from
// the probe, so tools/list does not start a server process (docs/design.md, section 5.1, step 2).
func (s *Session) toolsList(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	if s.currentState() != StateBound {
		tools := append(append([]json.RawMessage{}, s.project.probe.Tools...), injectedTools...)
		return result(m.ID, map[string]any{"tools": tools})
	}
	reply := s.forward(ctx, m)
	var params struct {
		Cursor string `json:"cursor"`
	}
	_ = json.Unmarshal(m.Params, &params)
	if reply.Error != nil || params.Cursor != "" {
		return reply
	}
	var r map[string]json.RawMessage
	var tools []json.RawMessage
	if json.Unmarshal(reply.Result, &r) != nil || json.Unmarshal(r["tools"], &tools) != nil {
		return reply
	}
	b, err := json.Marshal(append(tools, injectedTools...))
	if err != nil {
		return reply
	}
	r["tools"] = b
	return result(m.ID, r)
}

// logWriter sends a server's standard error to the log, one entry a write.
type logWriter struct {
	log     *slog.Logger
	session string
}

func (w *logWriter) Write(p []byte) (int, error) {
	for line := range strings.SplitSeq(strings.TrimRight(string(p), "\n"), "\n") {
		w.log.Info("server stderr", "session", w.session, "line", truncate([]byte(line)))
	}
	return len(p), nil
}

// truncate keeps log entries small: a hostile server could write a line of many megabytes.
func truncate(b []byte) string {
	const limit = 1000
	if len(b) > limit {
		return string(b[:limit]) + "..."
	}
	return string(b)
}
