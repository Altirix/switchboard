package relay

import (
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// A report answers the session's commit when it names that commit. A refusal with no commit refuses the branch name,
// so it answers every commit. A report on another branch or another commit does not answer.
func TestAnswers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		e    gateway.Event
		want bool
	}{
		{gateway.Event{Type: gateway.EventBranchPushed, Branch: "agent/a", Commit: "c1"}, true},
		{gateway.Event{Type: gateway.EventBranchPushed, Branch: "agent/a", Commit: "c0"}, false},
		{gateway.Event{Type: gateway.EventBranchPushed, Branch: "agent/a"}, false},
		{gateway.Event{Type: gateway.EventBranchPushed, Branch: "agent/b", Commit: "c1"}, false},
		{gateway.Event{Type: gateway.EventPushRefused, Branch: "agent/a", Commit: "c1"}, true},
		{gateway.Event{Type: gateway.EventPushRefused, Branch: "agent/a"}, true},
		{gateway.Event{Type: gateway.EventPushRefused, Branch: "agent/a", Commit: "c0"}, false},
		{gateway.Event{Type: gateway.EventPushRefused, Branch: "agent/b"}, false},
		{gateway.Event{Type: gateway.EventSynced, Branch: "agent/a", Commit: "c1"}, false},
	}
	for _, tt := range tests {
		if got := answers(tt.e, "agent/a", "c1"); got != tt.want {
			t.Errorf("answers(%+v) = %v, want %v", tt.e, got, tt.want)
		}
	}
	for _, tt := range []struct {
		e    gateway.Event
		want string
	}{
		{gateway.Event{Type: gateway.EventPushRefused, Commit: "c1", Detail: "x"}, "refused: x"},
		{gateway.Event{Type: gateway.EventPushRefused, Detail: "x"}, "refused: x"},
		{gateway.Event{Type: gateway.EventPushRefused, Commit: "c0", Detail: "x"}, "an older commit was refused; waiting for the relay"},
	} {
		if got := describe(tt.e, "c1"); got != tt.want {
			t.Errorf("describe(%+v) = %q, want %q", tt.e, got, tt.want)
		}
	}
}
