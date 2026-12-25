package edge

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/calllog"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/logtext"
)

// The byte limits of the call log. The journal splits a line at 48 KiB, and JSON can double each byte.
const (
	maxLogArguments = 6 << 10
	maxLogOutput    = 16 << 10
	maxLogDetail    = 512
)

// How a tools/call ended, in the call log and the metrics.
const (
	resultOK        = "ok"
	resultError     = "error"     // The tool gave an error.
	resultFailed    = "failed"    // The server gave a protocol error, or no answer.
	resultRefused   = "refused"   // The edge refused the call.
	resultCancelled = "cancelled" // The client went away.
)

// call is one tools/call.
type call struct {
	request
	// server is nil for a name with no server of the path.
	server    *server
	tool      string
	arguments json.RawMessage
	start     time.Time
}

// find reads the name of the tool: <server>_<tool> on a path with several servers. No server name has a "_".
func (e *Edge) find(req request) (call, bool) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(req.msg.Params, &p) != nil || p.Name == "" {
		return call{}, false
	}
	c := call{request: req, tool: p.Name, arguments: p.Arguments, start: e.opt.Now()}
	if len(req.cfg.Servers) == 1 {
		c.server = e.servers[req.cfg.Servers[0]]
	} else if name, tool, ok := strings.Cut(p.Name, "_"); ok && slices.Contains(req.cfg.Servers, name) {
		c.server, c.tool = e.servers[name], tool
	}
	return c, true
}

// callTool passes a tools/call to its server. It reports false when the client went away.
func (e *Edge) callTool(ctx context.Context, req request) (jsonrpc.Message, bool) {
	c, ok := e.find(req)
	if !ok {
		return jsonrpc.NewError(req.msg.ID, jsonrpc.CodeInvalidParams, "tools/call needs the name of a tool"), true
	}
	if c.server == nil || slices.Contains(c.server.deny, c.tool) {
		// A denied tool gives the same answer as one that does not exist.
		reply := jsonrpc.NewError(req.msg.ID, jsonrpc.CodeInvalidParams, "there is no such tool")
		e.metrics.refused(req.path, req.client, "tool")
		e.ended(c, resultRefused, "", reply)
		return reply, true
	}
	params, err := json.Marshal(struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments,omitempty"`
	}{c.tool, c.arguments})
	if err != nil {
		return jsonrpc.NewError(req.msg.ID, jsonrpc.CodeInvalidParams, "the arguments are not valid"), true
	}
	timeout := time.Duration(req.cfg.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reply, err := c.server.request(callCtx, "tools/call", params)
	switch {
	case ctx.Err() != nil:
		e.ended(c, resultCancelled, "", jsonrpc.Message{})
		return jsonrpc.Message{}, false
	case err != nil:
		if callCtx.Err() != nil {
			err = context.DeadlineExceeded
		}
		reply = jsonrpc.NewError(req.msg.ID, jsonrpc.CodeInternalError, noAnswer(c.server.name, timeout, err))
		e.ended(c, resultFailed, err.Error(), reply)
		return reply, true
	case reply.Error != nil:
		e.ended(c, resultFailed, reply.Error.Message, reply)
	default:
		e.ended(c, outcome(reply.Result), "", reply)
	}
	reply.ID = req.msg.ID
	if req.modern && reply.Error == nil {
		return e.completeCall(reply), true
	}
	return reply, true
}

// outcome tells whether the tool gave an error.
func outcome(res json.RawMessage) string {
	var r struct {
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(res, &r) == nil && r.IsError {
		return resultError
	}
	return resultOK
}

// completeCall adds what version 2026-07-28 wants in the result of a server that speaks an older version.
func (e *Edge) completeCall(reply jsonrpc.Message) jsonrpc.Message {
	var res map[string]json.RawMessage
	if json.Unmarshal(reply.Result, &res) != nil || res == nil {
		return jsonrpc.NewError(reply.ID, jsonrpc.CodeInternalError, "the server's result is not an object")
	}
	res["resultType"] = json.RawMessage(`"complete"`)
	if res["_meta"] == nil {
		res["_meta"], _ = json.Marshal(map[string]any{metaServerInfo: e.info()}) // It always encodes.
	}
	m, err := jsonrpc.NewResult(reply.ID, res)
	if err != nil {
		return jsonrpc.NewError(reply.ID, jsonrpc.CodeInternalError, "cannot encode the answer")
	}
	return m
}

// ended logs and counts a call.
func (e *Edge) ended(c call, result, detail string, reply jsonrpc.Message) {
	took := e.opt.Now().Sub(c.start)
	serverName, tool := "", otherTool
	if c.server != nil {
		serverName = c.server.name
		if c.server.lists(c.tool) {
			tool = c.tool
		}
	}
	e.metrics.called(c.path, serverName, tool, c.client, result, took)
	mode := e.cfg.CallLog
	if mode == calllog.Off {
		return
	}
	attrs := []any{
		slog.String("client", logtext.Clean(c.client)), slog.String("scope", logtext.Clean(c.scope)), slog.String("user", logtext.Clean(c.user)),
		slog.String("path", c.path), slog.String("server", serverName), slog.String("tool", logtext.Clean(logtext.Bound(c.tool, maxName))),
		slog.String("result", result), slog.String("detail", logtext.Clean(logtext.Bound(detail, maxLogDetail))),
		slog.Float64("seconds", took.Seconds()), slog.Int("size", len(reply.Result)),
	}
	if mode != calllog.NoArguments {
		attrs = append(attrs,
			slog.String("arguments", logtext.Clean(logtext.Bound(string(c.arguments), maxLogArguments))), slog.Int("argumentsSize", len(c.arguments)),
			slog.String("output", logtext.Clean(logtext.Bound(string(reply.Result), maxLogOutput))))
	}
	e.opt.Log.Info("tool call", attrs...)
}
