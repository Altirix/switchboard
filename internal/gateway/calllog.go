package gateway

import (
	"log/slog"

	"github.com/Altirix/switchboard/internal/logtext"
)

// This file is the call log: one log line for each tools/call that ended (docs/gateway.md, section 12.4). The session
// page keeps the last calls of a session in memory only.

// The values of Config.CallLog.
const (
	// CallLogFull logs each call with its arguments. It is the default.
	CallLogFull = "full"
	// CallLogNoArguments logs each call without its arguments.
	CallLogNoArguments = "no-arguments"
	// CallLogOff logs no call.
	CallLogOff = "off"
)

// logCall writes the line of one call. The strings in c are bounded, so an agent cannot make a line of any size.
func (s *Session) logCall(c Call) {
	mode := s.srv.cfg.CallLog
	if mode == CallLogOff {
		return
	}
	attrs := []any{
		slog.String("actor", logtext.Clean(s.actor())), slog.String("user", logtext.Clean(s.edge.user)),
		slog.String("project", s.project.Name), slog.String("endpoint", s.endpoint.name), slog.String("session", s.id),
		slog.String("tool", c.Tool), slog.String("result", c.Result), slog.String("detail", c.Detail),
		slog.Float64("seconds", c.Duration.Seconds()), slog.Int("size", c.Size),
	}
	if mode != CallLogNoArguments {
		attrs = append(attrs, slog.String("arguments", c.Args), slog.Int("argumentsSize", c.ArgsSize))
	}
	s.srv.opt.Log.Info("tool call", attrs...)
}
