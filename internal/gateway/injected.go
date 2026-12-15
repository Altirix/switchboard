package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// coreTools are the injected tools of the core (docs/design.md, section 6.4). Capabilities add theirs.
func coreTools() []Tool {
	return []Tool{
		{
			Definition: json.RawMessage(`{"name":"workspace_status","description":"Show this session: its id, project, state, times, and what each capability holds, such as the branch. Call it when you are not sure which session, branch or server you use.","inputSchema":{"type":"object","properties":{}}}`),
			Call: func(_ context.Context, s *Session, _ json.RawMessage) (string, error) {
				return s.statusText()
			},
		},
		{
			Definition: json.RawMessage(`{"name":"workspace_restart","description":"Stop the server process of this session. The next tool call starts a new one in the same work directory. Call it when a tool says that the server process stopped. Open state in the old process is lost; files stay.","inputSchema":{"type":"object","properties":{}}}`),
			Call: func(_ context.Context, s *Session, _ json.RawMessage) (string, error) {
				if err := s.restart(); err != nil {
					return "", err
				}
				return "The server process stopped. The next tool call starts a new one.", nil
			},
		},
	}
}

func textResult(id json.RawMessage, text string, isError bool) jsonrpc.Message {
	return result(id, map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError})
}

// injectedCall handles a tools/call of an injected tool. It reports false for every other tool.
func (s *Session) injectedCall(ctx context.Context, m jsonrpc.Message) (jsonrpc.Message, bool) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidParams, "tools/call params must be an object with a name"), true
	}
	t, ok := s.project.kind.tools[p.Name]
	if !ok {
		return jsonrpc.Message{}, false
	}
	if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
		p.Arguments = json.RawMessage(`{}`)
	}
	text, err := t.Call(ctx, s, p.Arguments)
	if err != nil {
		return textResult(m.ID, err.Error(), true), true
	}
	return textResult(m.ID, text, false), true
}

// checkCall asks the capabilities whether a call of a server tool may pass.
func (s *Session) checkCall(ctx context.Context, m jsonrpc.Message) error {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return errors.New("tools/call params must be an object with a name")
	}
	for _, c := range s.project.kind.caps {
		if cc, ok := c.(CallChecker); ok {
			if err := cc.CheckCall(ctx, s, p.Name, p.Arguments); err != nil {
				return err
			}
		}
	}
	return nil
}

// Status is what workspace_status returns, as JSON text.
type Status struct {
	Session         string         `json:"session"`
	Project         string         `json:"project"`
	Kind            string         `json:"kind"`
	Client          string         `json:"client"`
	State           State          `json:"state"`
	ProtocolVersion string         `json:"protocolVersion"`
	Created         time.Time      `json:"created"`
	LastActive      time.Time      `json:"lastActive"`
	IdleTimeout     string         `json:"idleTimeout"`
	Capabilities    map[string]any `json:"capabilities,omitempty"`
}

func (s *Session) status() Status {
	s.mu.Lock()
	st := Status{
		Session: s.id, Project: s.project.Name, Kind: s.project.Kind, Client: s.client, State: s.state,
		ProtocolVersion: s.version, Created: s.created.UTC(), LastActive: s.lastActive.UTC(),
		IdleTimeout: time.Duration(s.project.kind.IdleTimeout).String(),
	}
	s.mu.Unlock()
	for _, c := range s.project.kind.caps {
		if r, ok := c.(StatusReporter); ok {
			if st.Capabilities == nil {
				st.Capabilities = map[string]any{}
			}
			st.Capabilities[c.Name()] = r.Status(s)
		}
	}
	return st
}

func (s *Session) statusText() (string, error) {
	b, err := json.MarshalIndent(s.status(), "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// toolsList gives the server's tools and the injected tools. Before the session binds, the server's tools come from
// the probe, so tools/list does not start a server process (docs/design.md, section 5.1, step 2).
func (s *Session) toolsList(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	injected := s.project.kind.toolDefs
	if s.currentState() != StateBound {
		tools := append(append([]json.RawMessage{}, s.project.kind.probe.Tools...), injected...)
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
	b, err := json.Marshal(append(tools, injected...))
	if err != nil {
		return reply
	}
	r["tools"] = b
	return result(m.ID, r)
}

// logWriter sends a server's standard error to the log, one entry a line.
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
