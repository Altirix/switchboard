package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// coreTools are the injected tools of the core (docs/design.md, section 6.4). Capabilities add theirs.
func coreTools() []Tool {
	return []Tool{
		{
			Definition: json.RawMessage(`{"name":"workspace_status","description":"Show this session: its id, project, state, times, and what each capability holds, such as the branch. Call it when you are not sure which session, branch or server you use.","inputSchema":{"type":"object","properties":{}}}`),
			Call: func(_ context.Context, s *Session, _ json.RawMessage) (string, error) {
				b, err := json.MarshalIndent(s.status(), "", "  ")
				return string(b), err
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

// toolResult is a tool result with one text. An error gives its message, with isError set.
func toolResult(id json.RawMessage, text string, err error) jsonrpc.Message {
	if err != nil {
		text = err.Error()
	}
	return result(id, map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": err != nil})
}

// call runs an injected tool, or asks the capabilities whether a call of a server tool may pass and forwards it.
func (s *Session) call(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	name, args, err := callParams(m.Params)
	if err != nil {
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidParams, err.Error())
	}
	if t, ok := s.project.kind.tools[name]; ok {
		if len(args) == 0 || string(args) == "null" {
			args = json.RawMessage(`{}`)
		}
		text, err := t.Call(ctx, s, args)
		return toolResult(m.ID, text, err)
	}
	if !s.endpoint.tools.Allows(name) {
		return s.endpoint.refuse(m.ID)
	}
	for _, cc := range hooks[CallChecker](s.project.kind.caps) {
		if err := cc.CheckCall(ctx, s, name, args); err != nil {
			return toolResult(m.ID, "", err)
		}
	}
	s.runStarters(ctx)
	reply := s.forward(ctx, m)
	ok := answered(reply)
	for _, o := range hooks[CallObserver](s.project.kind.caps) {
		if ok {
			o.Called(ctx, s, name, args)
		}
	}
	return reply
}

// runStarters starts the server, then runs the Starters once for its process. A start that fails is left to
// forward, which reports it.
func (s *Session) runStarters(ctx context.Context) {
	var starters []Starter
	for _, st := range hooks[Starter](s.project.kind.caps) {
		starters = append(starters, st)
	}
	if len(starters) == 0 {
		return
	}
	proc, err := s.bind(ctx)
	if err != nil {
		return
	}
	s.mu.Lock()
	fresh := s.startedFor != proc
	s.startedFor = proc
	s.mu.Unlock()
	if fresh {
		for _, st := range starters {
			st.Started(ctx, s)
		}
	}
}

// answered reports whether a tools/call reply is a result without isError.
func answered(reply jsonrpc.Message) bool {
	var r struct {
		IsError bool `json:"isError"`
	}
	return reply.Error == nil && reply.Result != nil && json.Unmarshal(reply.Result, &r) == nil && !r.IsError
}

// errCallParams refuses tools/call params that the gateway and the server could read in two ways.
var errCallParams = errors.New("tools/call params must be an object with a name, and each key only once; " +
	"no other key may match \"name\" or \"arguments\" when case is ignored")

// callParams reads the name and the arguments of tools/call params. The server gets the params as they are, and
// its JSON parser may take the first of two equal keys, or match keys without case. So the gateway refuses params
// with a key twice, or with a key such as "Name": the CallCheckers must see what the server sees. It runs on each
// call, so it scans the bytes itself and allocates little.
func callParams(params json.RawMessage) (string, json.RawMessage, error) {
	if !json.Valid(params) {
		return "", nil, errCallParams
	}
	i := skipSpace(params, 0)
	if params[i] != '{' {
		return "", nil, errCallParams
	}
	var name, args json.RawMessage
	var keys objectKeys
	for i = skipSpace(params, i+1); params[i] != '}'; i = skipSpace(params, i) {
		if params[i] == ',' {
			i = skipSpace(params, i+1)
		}
		// The JSON is valid, so a key, a colon and a value follow.
		end := stringEnd(params, i)
		key := jsonBytes(params[i:end])
		i = skipSpace(params, skipSpace(params, end)+1)
		vEnd := valueEnd(params, i)
		if !keys.add(key) {
			return "", nil, errCallParams
		}
		switch {
		case string(key) == "name":
			name = params[i:vEnd]
		case string(key) == "arguments":
			args = params[i:vEnd]
		case bytes.EqualFold(key, keyName), bytes.EqualFold(key, keyArguments):
			return "", nil, errCallParams
		}
		i = vEnd
	}
	switch {
	case name == nil, string(name) == "null": // As for encoding/json, null leaves the name empty.
		return "", args, nil
	case name[0] != '"':
		return "", nil, errCallParams
	}
	return string(jsonBytes(name)), args, nil
}

// The keys that callParams reads, for bytes.EqualFold.
var keyName, keyArguments = []byte("name"), []byte("arguments")

// objectKeys finds a key that an object gives twice. Most objects have a few keys: an array holds them without an
// allocation, and a map takes over when there are more.
type objectKeys struct {
	few  [8][]byte
	n    int
	many map[string]bool
}

// add reports false when the key is there already.
func (k *objectKeys) add(key []byte) bool {
	if k.many == nil && k.n < len(k.few) {
		for _, f := range k.few[:k.n] {
			if bytes.Equal(f, key) {
				return false
			}
		}
		k.few[k.n] = key
		k.n++
		return true
	}
	if k.many == nil {
		k.many = map[string]bool{}
		for _, f := range k.few {
			k.many[string(f)] = true
		}
	}
	if k.many[string(key)] {
		return false
	}
	k.many[string(key)] = true
	return true
}

// jsonBytes decodes a valid JSON string. A string without escapes and with valid UTF-8 needs no decoder and no copy.
func jsonBytes(b []byte) []byte {
	if inner := b[1 : len(b)-1]; bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
		return inner
	}
	var s string
	_ = json.Unmarshal(b, &s) // b is a valid JSON string.
	return []byte(s)
}

// The scanners below read valid JSON only: callParams checks it first.

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// stringEnd gives the index after the string that starts at i.
func stringEnd(b []byte, i int) int {
	for i++; b[i] != '"'; {
		if b[i] == '\\' {
			i += 2 // The escape and the byte after it.
		} else {
			i++
		}
	}
	return i + 1
}

// valueEnd gives the index after the value that starts at i.
func valueEnd(b []byte, i int) int {
	switch b[i] {
	case '"':
		return stringEnd(b, i)
	case '{', '[':
		depth := 0
		for {
			switch b[i] {
			case '"':
				i = stringEnd(b, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
	}
	for i < len(b) && !strings.ContainsRune(",}] \t\r\n", rune(b[i])) {
		i++
	}
	return i
}

// Status is what workspace_status returns, as JSON text.
type Status struct {
	Session string `json:"session"`
	Project string `json:"project"`
	Kind    string `json:"kind"`
	// Endpoint is the session's endpoint, or "" for the project's own.
	Endpoint        string           `json:"endpoint,omitempty"`
	Client          string           `json:"client"`
	State           State            `json:"state"`
	ProtocolVersion string           `json:"protocolVersion"`
	Created         time.Time        `json:"created"`
	LastActive      time.Time        `json:"lastActive"`
	IdleTimeout     string           `json:"idleTimeout"`
	Sidecars        []sidecar.Status `json:"sidecars,omitempty"`
	Capabilities    map[string]any   `json:"capabilities,omitempty"`
}

func (s *Session) status() Status {
	s.mu.Lock()
	st := Status{
		Session: s.id, Project: s.project.Name, Kind: s.project.Kind, Endpoint: s.endpoint.name, Client: s.client, State: s.state,
		ProtocolVersion: s.version, Created: s.created.UTC(), LastActive: s.lastActive.UTC(),
		IdleTimeout: time.Duration(s.project.kind.IdleTimeout).String(),
	}
	s.mu.Unlock()
	st.Sidecars = s.sidecarStatus()
	for name, r := range hooks[StatusReporter](s.project.kind.caps) {
		if st.Capabilities == nil {
			st.Capabilities = map[string]any{}
		}
		st.Capabilities[name] = r.Status(s)
	}
	return st
}

// toolsList gives the server's tools that the endpoint allows, and the injected tools. Before the session binds,
// the server's tools come from the probe, so tools/list does not start a server process (docs/design.md, section
// 5.1, step 2). Each page of the server is filtered; the first page also gets the injected tools.
func (s *Session) toolsList(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	injected := s.project.kind.toolDefs
	if s.State() != StateBound {
		return result(m.ID, map[string]any{"tools": slices.Concat(s.endpoint.listedTools(), injected)})
	}
	reply := s.forward(ctx, m)
	if reply.Error != nil {
		return reply
	}
	var params struct {
		Cursor string `json:"cursor"`
	}
	_ = json.Unmarshal(m.Params, &params)
	if params.Cursor != "" {
		injected = nil
	}
	var r map[string]json.RawMessage
	var tools []json.RawMessage
	if json.Unmarshal(reply.Result, &r) != nil || json.Unmarshal(r["tools"], &tools) != nil {
		if s.endpoint.tools != nil {
			// A list that cannot be filtered must not reach the client.
			return jsonrpc.NewError(m.ID, jsonrpc.CodeInternalError, "the server's tools/list result has no list of tools")
		}
		return reply
	}
	if s.endpoint.tools == nil && len(injected) == 0 {
		return reply
	}
	b, err := json.Marshal(append(s.endpoint.visible(tools), injected...))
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
