package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/logtext"
)

// This file is how a session handles the client's messages: requests, notifications and the replies of its server.

// maxReplyBytes bounds the replies of one POST. A batch of small requests must not make a reply of any size.
const maxReplyBytes = 16 << 20

// errReplyFull answers the requests of a POST after its replies reach maxReplyBytes. They do not run.
var errReplyFull = &jsonrpc.Error{Code: CodeReplyTooLarge, Message: "the replies of this POST are over 16 MiB, so this request did not run; send it in a new POST"}

// handleAll handles the messages of one POST in order and returns the responses to its requests. When the replies
// reach maxReplyBytes, the requests that follow get errReplyFull and do not run.
func (s *Session) handleAll(ctx context.Context, msgs []jsonrpc.Message) []jsonrpc.Message {
	s.active(1)
	defer s.active(-1)
	var replies []jsonrpc.Message
	size := 0
	for _, m := range msgs {
		switch m.Kind() {
		case jsonrpc.Request:
			if size > maxReplyBytes {
				replies = append(replies, replyError(m.ID, errReplyFull))
				continue
			}
			r := s.request(ctx, m)
			size += replySize(r)
			replies = append(replies, r)
		case jsonrpc.Notification:
			s.notification(ctx, m)
		case jsonrpc.Response:
			s.toChild(ctx, m)
		default:
			replies = append(replies, jsonrpc.NewError(nil, jsonrpc.CodeInvalidRequest, "not a valid JSON-RPC 2.0 message"))
		}
	}
	return replies
}

// replySize is about the encoded size of a reply. It counts the parts that can be large.
func replySize(m jsonrpc.Message) int {
	n := len(m.ID) + len(m.Result)
	if m.Error != nil {
		n += len(m.Error.Message) + len(m.Error.Data)
	}
	return n
}

func (s *Session) request(ctx context.Context, m jsonrpc.Message) jsonrpc.Message {
	if s.leaving() {
		return replyError(m.ID, errGone)
	}
	switch m.Method {
	case "ping":
		return result(m.ID, map[string]any{})
	case "initialize":
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidRequest, "the session is already initialized")
	case "tools/list":
		return s.toolsList(ctx, m)
	case "tools/call":
		start := s.srv.opt.Now()
		reply := s.call(ctx, m)
		c := callOf(m, reply, start, s.srv.opt.Now())
		s.recordCall(c)
		s.logCall(c)
		return s.withNotices(reply)
	}
	return s.forward(ctx, m, nil)
}

// callOf describes a tools/call and its reply for the portal and the call log.
func callOf(m, reply jsonrpc.Message, start, end time.Time) Call {
	name, args, _ := callParams(m.Params)
	c := Call{
		Time: start.UTC(), Tool: logtext.Bound(name, maxTool), Duration: end.Sub(start), Size: len(reply.Result), Result: "ok",
		Args: logtext.Bound(string(args), maxArgs), ArgsSize: len(args),
	}
	if reply.Error != nil {
		c.Result, c.Detail = "failed", logtext.Bound(reply.Error.Message, maxDetail)
		return c
	}
	var r struct {
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(reply.Result, &r) == nil && r.IsError {
		c.Result = "error"
	}
	return c
}

func (s *Session) notification(ctx context.Context, m jsonrpc.Message) {
	switch m.Method {
	case "notifications/initialized":
		// The gateway sends its own to the server when it binds.
		return
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return
		}
		if cancel := locked(&s.mu, func() context.CancelCauseFunc { return s.inflight[jsonrpc.IDKey(p.RequestID)] }); cancel != nil {
			cancel(errClientCancelled)
		}
		return
	}
	s.toChild(ctx, m)
}

// toChild passes a message to the server when there is one, and drops it when there is none.
func (s *Session) toChild(ctx context.Context, m jsonrpc.Message) {
	if proc := locked(&s.mu, func() *child.Process { return s.proc }); proc != nil {
		_ = proc.Send(ctx, m)
	}
}

// forward sends a request to the server, binding the session first when needed, and gives the response the
// client's id. before, when set, runs between the bind and the request, inside the same time limit and cancellation.
func (s *Session) forward(ctx context.Context, m jsonrpc.Message, before func(context.Context, *child.Process)) jsonrpc.Message {
	ctx, stop := context.WithTimeout(ctx, time.Duration(s.project.kind.CallTimeout))
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// The id is the key of notifications/cancelled. Two calls with one id would share it. The call is in inflight
	// before it binds, so an end that starts at any later moment cancels it: it never reaches a stopping server.
	key := jsonrpc.IDKey(m.ID)
	s.mu.Lock()
	if _, dup := s.inflight[key]; dup {
		s.mu.Unlock()
		return jsonrpc.NewError(m.ID, jsonrpc.CodeInvalidRequest, "a request with this id is already running in this session")
	}
	s.inflight[key] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
	}()
	if err := s.srv.kindReady(s.project.kind, s.endpoint); err != nil {
		return jsonrpc.NewError(m.ID, CodeRunnerAway, err.Error())
	}
	proc, err := s.bind(ctx)
	if err != nil {
		if re, ok := errors.AsType[*jsonrpc.Error](err); ok {
			return replyError(m.ID, re)
		}
		if errors.Is(err, errRunnerAway) {
			return jsonrpc.NewError(m.ID, CodeRunnerAway, err.Error())
		}
		return jsonrpc.NewError(m.ID, CodeServerStart, "the server did not start: "+err.Error())
	}
	if before != nil {
		before(ctx, proc)
	}
	childID, ch, err := proc.Begin(ctx, m.Method, m.Params)
	if err != nil {
		if ctx.Err() != nil {
			return s.cancelled(ctx, m.ID)
		}
		return replyError(m.ID, errStopped)
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return replyError(m.ID, errStopped)
		}
		resp.ID = m.ID
		return resp
	case <-ctx.Done():
		_ = proc.Abandon(ctx, childID, context.Cause(ctx).Error())
		return s.cancelled(ctx, m.ID)
	}
}

// cancelled is the reply to a call whose context ended.
func (s *Session) cancelled(ctx context.Context, id json.RawMessage) jsonrpc.Message {
	cause := context.Cause(ctx)
	if errors.Is(cause, context.DeadlineExceeded) {
		return jsonrpc.NewError(id, CodeCallTimeout, fmt.Sprintf("the call took longer than %s and was cancelled", time.Duration(s.project.kind.CallTimeout)))
	}
	if errors.Is(cause, errEnding) {
		return jsonrpc.NewError(id, CodeSessionEnding, "the call was cancelled: "+cause.Error()+"; initialize a new one")
	}
	if errors.Is(cause, errRunnerAway) {
		return jsonrpc.NewError(id, CodeRunnerAway, "the call was cancelled: "+cause.Error())
	}
	return jsonrpc.NewError(id, jsonrpc.CodeInternalError, "the call was cancelled: "+cause.Error())
}

// The errors of a session that cannot take a call.
var (
	errStopped = &jsonrpc.Error{Code: CodeServerStopped, Message: "the server process stopped; call workspace_restart to start a new one"}
	errGone    = &jsonrpc.Error{Code: CodeSessionEnding, Message: "the session is ending; initialize a new one"}
)

func replyError(id json.RawMessage, e *jsonrpc.Error) jsonrpc.Message {
	return jsonrpc.NewError(id, e.Code, e.Message)
}

func result(id json.RawMessage, v any) jsonrpc.Message {
	m, err := jsonrpc.NewResult(id, v)
	if err != nil {
		return jsonrpc.NewError(id, jsonrpc.CodeInternalError, err.Error())
	}
	return m
}
