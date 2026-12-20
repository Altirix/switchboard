package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// Capability is one module of docs/design.md, section 3. The core imports no capability. The command builds them
// from Options.Capabilities, one for each kind that names it. A capability implements any of the hook
// interfaces below.
type Capability interface {
	Name() string
}

// Factory makes a capability for one kind.
type Factory func(env CapabilityEnv) (Capability, error)

// CapabilityEnv is what a factory gets.
type CapabilityEnv struct {
	KindName string
	Kind     Kind
	Config   *Config
	// State is the gateway's store. A capability keeps what must survive a restart in its own collections there.
	State *state.Store
	Log   *slog.Logger
	// Builds runs a build on the runner of the gateway's host, or is nil without it.
	Builds BuildRunner
}

// RelayBook keeps what the relay reports. The relay capability implements it, and Options.Relay gives it to the
// gateway. Apply runs in the transaction that removes the report's command from the outbox.
type RelayBook interface {
	Apply(tx *state.Tx, rep relayapi.Report, now time.Time) error
}

// Opener is called when a session starts, with the query of its initialize request. It may refuse the session.
type Opener interface {
	Open(s *Session, query url.Values) error
}

// Preparer is called when a session binds, before its server starts. It may set the work directory.
type Preparer interface {
	Prepare(ctx context.Context, s *Session) error
}

// Recoverer reads back what a capability keeps for a session from the session's directory, after a gateway restart.
// The gateway then runs the end path of the orphaned session (docs/design.md, section 5.6). An error parks it.
type Recoverer interface {
	Recover(s *Session) error
}

// Ender is called on the end path, after the server has stopped, in the order of the kind's capability list. An
// error parks the session: the gateway keeps its directory.
type Ender interface {
	End(ctx context.Context, s *Session, reason string) error
}

// Releaser is called when a session is gone, parked or not, so a capability can free what it holds.
type Releaser interface {
	Release(s *Session)
}

// ToolProvider adds tools to every tools/list of the kind.
type ToolProvider interface {
	Tools() []Tool
}

// StatusReporter adds a part to workspace_status.
type StatusReporter interface {
	Status(s *Session) any
}

// CallChecker may refuse a tools/call of the server's own tools before it reaches the server.
type CallChecker interface {
	CheckCall(ctx context.Context, s *Session, tool string, args json.RawMessage) error
}

// CallObserver sees each call of a server tool that the server answered without an error, after the answer. It
// runs before the agent gets the answer, so a notice that it adds rides on that answer.
type CallObserver interface {
	Called(ctx context.Context, s *Session, tool string, args json.RawMessage)
}

// Starter is called once for each server process, after it started and before the first call of the agent reaches
// it. It may call the server with CallServer. A restarted server is a new process.
type Starter interface {
	Started(ctx context.Context, s *Session)
}

// Locker gives the paths of the work directory that the server may not write, such as the units that the session
// does not hold (docs/design.md, section 9.4, layer 2). Only the runner enforces them: without it, the gateway asks
// no Locker. The paths are relative to the work directory.
type Locker interface {
	Locked(ctx context.Context, s *Session) []string
}

// Observer sees each event that a session emits, after the event log has it. It runs in the emitter's goroutine,
// which may hold the emitting capability's locks: it must not call back into that capability.
type Observer interface {
	Observe(s *Session, e Event)
}

// PolicyProvider adds to the gate policy that the relay gets for a project's branch.
type PolicyProvider interface {
	Policy(ctx context.Context, p Project, branch string, pol *gate.Policy) error
}

// Tool is an injected tool (docs/design.md, section 6.4).
type Tool struct {
	// Definition is the tool's entry in tools/list. Its name is the tool's name.
	Definition json.RawMessage
	// Call runs the tool. An error becomes a tool result with isError set, which the agent reads.
	Call func(ctx context.Context, s *Session, args json.RawMessage) (string, error)
}

// Name reads the tool's name from its definition.
func (t Tool) Name() string {
	var d struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(t.Definition, &d)
	return d.Name
}
