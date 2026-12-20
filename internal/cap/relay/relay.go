package relay

import (
	"context"
	"fmt"
	"time"

	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
)

// Name is the capability's name in a kind's capability list.
const Name = "relay"

// PushWait is how long the end path waits for the relay's report on the last commit.
var PushWait = 5 * time.Minute

// Capability is the relay capability of one kind. The book holds the relay's reports.
type Capability struct {
	book *Book
}

// New gives the capability's factory. Every kind shares the book.
func New(book *Book) gateway.Factory {
	return func(gateway.CapabilityEnv) (gateway.Capability, error) { return Capability{book: book}, nil }
}

// Name gives the capability's name.
func (Capability) Name() string { return Name }

// End waits for the relay's report on the last published commit. A refusal or no report parks the session, so its
// work stays.
func (c Capability) End(ctx context.Context, s *gateway.Session, _ string) error {
	return c.book.WaitPushed(ctx, s)
}

// WaitPushed waits until the relay pushed the session's last published commit, for at most PushWait. A session that
// published nothing waits for nothing.
func (b *Book) WaitPushed(ctx context.Context, s *gateway.Session) error {
	branch, commit, _, ok := workspace.Published(s)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, PushWait)
	defer cancel()
	p, err := b.WaitPush(ctx, s.Project().Name, branch, func(p Push) bool { return answers(p, commit) })
	switch {
	case err != nil:
		return fmt.Errorf("no report from the relay on %s of branch %s: %w", kit.Short(commit), branch, err)
	case !p.Pushed:
		return fmt.Errorf("the relay refused %s of branch %s: %s", kit.Short(commit), branch, p.Detail)
	}
	return nil
}

// Status adds the push state of the last published commit to workspace_status.
func (c Capability) Status(s *gateway.Session) any {
	branch, commit, _, ok := workspace.Published(s)
	if !ok {
		return map[string]any{"push": "nothing published yet"}
	}
	p, found, err := c.book.LastPush(context.Background(), s.Project().Name, branch)
	switch {
	case err != nil:
		return map[string]any{"push": "cannot read the relay's report: " + err.Error()}
	case !found:
		return map[string]any{"push": "waiting for the relay"}
	}
	return map[string]any{"push": describe(p, commit)}
}

// answers reports whether a report is the answer on commit: its push, or a refusal of it. A refusal with no commit
// is of the branch as a whole, so it answers too.
func answers(p Push, commit string) bool {
	return p.Commit == commit || !p.Pushed && p.Commit == ""
}

func describe(p Push, commit string) string {
	switch {
	case !p.Pushed && answers(p, commit):
		return "refused: " + p.Detail
	case !p.Pushed:
		return "an older commit was refused; waiting for the relay"
	case p.Commit == commit:
		return "pushed"
	default:
		return "an older commit was pushed; waiting for the relay"
	}
}
