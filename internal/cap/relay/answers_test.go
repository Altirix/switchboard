package relay

import (
	"testing"
)

// A report answers the session's commit when it names that commit. A refusal with no commit refuses the branch name,
// so it answers every commit.
func TestAnswers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		p    Push
		want bool
	}{
		{Push{Pushed: true, Commit: "c1"}, true},
		{Push{Pushed: true, Commit: "c0"}, false},
		{Push{Pushed: true}, false},
		{Push{Commit: "c1"}, true},
		{Push{}, true},
		{Push{Commit: "c0"}, false},
	}
	for _, tt := range tests {
		if got := answers(tt.p, "c1"); got != tt.want {
			t.Errorf("answers(%+v) = %v, want %v", tt.p, got, tt.want)
		}
	}
	for _, tt := range []struct {
		p    Push
		want string
	}{
		{Push{Commit: "c1", Detail: "x"}, "refused: x"},
		{Push{Detail: "x"}, "refused: x"},
		{Push{Commit: "c0", Detail: "x"}, "an older commit was refused; waiting for the relay"},
	} {
		if got := describe(tt.p, "c1"); got != tt.want {
			t.Errorf("describe(%+v) = %q, want %q", tt.p, got, tt.want)
		}
	}
}
