// Package relay is the gateway side of the relay capability (docs/design.md, section 8.4). The relay itself runs
// elsewhere, as "switchboard relay": it pulls session branches from the gateway and pushes them to the remote. This
// capability makes the end path wait until the relay has pushed the session's last commit, or refused it.
package relay

import (
	"context"
	"fmt"
	"time"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
)

// Name is the capability's name.
const Name = "relay"

// PushWait is how long the end path waits for the relay's report on the last commit. When it does not come, the
// session is parked and keeps its clone.
var PushWait = 5 * time.Minute

// Capability waits for pushes.
type Capability struct{}

// New makes the capability for a kind.
func New(gateway.CapabilityEnv) (gateway.Capability, error) { return Capability{}, nil }

// Name gives the capability's name.
func (Capability) Name() string { return Name }

// End waits for the relay's report on the commit that the workspace published last.
func (Capability) End(ctx context.Context, s *gateway.Session, _ string) error {
	return WaitPushed(ctx, s)
}

// WaitPushed waits up to PushWait for the relay's report on the commit that the session published last. It gives an
// error when no report comes or the relay refused the commit, and nil when the session published nothing.
func WaitPushed(ctx context.Context, s *gateway.Session) error {
	branch, commit, seq, ok := workspace.Published(s)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, PushWait)
	defer cancel()
	e, err := s.WaitEvent(ctx, seq, func(e gateway.Event) bool { return answers(e, branch, commit) })
	if err != nil {
		return fmt.Errorf("no report from the relay on %s of branch %s: %w", short(commit), branch, err)
	}
	if e.Type == gateway.EventPushRefused {
		return fmt.Errorf("the relay refused %s of branch %s: %s", short(commit), branch, e.Detail)
	}
	return nil
}

// Status gives the relay's last report on the session's branch.
func (Capability) Status(s *gateway.Session) any {
	branch, commit, _, ok := workspace.Published(s)
	if !ok {
		return map[string]any{"push": "nothing published yet"}
	}
	return map[string]any{"push": pushState(s, branch, commit)}
}

// answers reports whether e is the relay's report on commit of branch. A refusal with no commit refuses the branch
// name itself, so it answers every commit of the branch.
func answers(e gateway.Event, branch, commit string) bool {
	switch e.Type {
	case gateway.EventBranchPushed:
		return e.Branch == branch && e.Commit == commit
	case gateway.EventPushRefused:
		return e.Branch == branch && (e.Commit == commit || e.Commit == "")
	}
	return false
}

func pushState(s *gateway.Session, branch, commit string) string {
	// The newest report wins. A zero wait reads what the log holds now.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	state := "waiting for the relay"
	seq := int64(0)
	for {
		e, err := s.WaitEvent(ctx, seq, func(e gateway.Event) bool {
			return (e.Type == gateway.EventBranchPushed || e.Type == gateway.EventPushRefused) && e.Branch == branch
		})
		if err != nil {
			return state
		}
		seq = e.Seq
		state = describe(e, commit)
	}
}

func describe(e gateway.Event, commit string) string {
	switch {
	case e.Type == gateway.EventPushRefused && (e.Commit == commit || e.Commit == ""):
		return "refused: " + e.Detail
	case e.Type == gateway.EventPushRefused:
		return "an older commit was refused; waiting for the relay"
	case e.Commit == commit:
		return "pushed"
	default:
		return "an older commit was pushed; waiting for the relay"
	}
}

func short(id string) string { return id[:min(12, len(id))] }
