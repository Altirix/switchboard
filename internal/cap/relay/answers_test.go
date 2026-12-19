package relay

import (
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// A report answers the session's commit when it names that commit. A refusal with no commit refuses the branch name,
// so it answers every commit.
func TestAnswers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		p    gateway.Push
		want bool
	}{
		{gateway.Push{Pushed: true, Commit: "c1"}, true},
		{gateway.Push{Pushed: true, Commit: "c0"}, false},
		{gateway.Push{Pushed: true}, false},
		{gateway.Push{Commit: "c1"}, true},
		{gateway.Push{}, true},
		{gateway.Push{Commit: "c0"}, false},
	}
	for _, tt := range tests {
		if got := answers(tt.p, "c1"); got != tt.want {
			t.Errorf("answers(%+v) = %v, want %v", tt.p, got, tt.want)
		}
	}
	for _, tt := range []struct {
		p    gateway.Push
		want string
	}{
		{gateway.Push{Commit: "c1", Detail: "x"}, "refused: x"},
		{gateway.Push{Detail: "x"}, "refused: x"},
		{gateway.Push{Commit: "c0", Detail: "x"}, "an older commit was refused; waiting for the relay"},
	} {
		if got := describe(tt.p, "c1"); got != tt.want {
			t.Errorf("describe(%+v) = %q, want %q", tt.p, got, tt.want)
		}
	}
}
