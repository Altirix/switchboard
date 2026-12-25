package gateway

import (
	"log/slog"

	"github.com/Altirix/switchboard/internal/calllog"
	"github.com/Altirix/switchboard/internal/logtext"
)

// This file is the call log: one log line for each tools/call that ended (docs/gateway.md, section 12.4). The session
// page keeps the last calls of a session in memory only.

// logCall writes the line of one call. The strings in c are bounded, so an agent cannot make a line of any size. Bound
// leaves no line break in them either. Clean says so to CodeQL, which knows it but not Bound.
func (s *Session) logCall(c Call) {
	mode := s.srv.cfg.CallLog
	if mode == calllog.Off {
		return
	}
	attrs := []any{
		slog.String("actor", logtext.Clean(s.actor())), slog.String("user", logtext.Clean(s.edge.user)),
		slog.String("project", logtext.Clean(s.project.Name)), slog.String("endpoint", s.endpoint.name), slog.String("session", s.id),
		slog.String("tool", logtext.Clean(c.Tool)), slog.String("result", c.Result), slog.String("detail", logtext.Clean(c.Detail)),
		slog.Float64("seconds", c.Duration.Seconds()), slog.Int("size", c.Size),
	}
	if mode != calllog.NoArguments {
		attrs = append(attrs, slog.String("arguments", logtext.Clean(c.Args)), slog.Int("argumentsSize", c.ArgsSize))
	}
	s.srv.opt.Log.Info("tool call", attrs...)
}
