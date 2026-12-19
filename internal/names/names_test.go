package names_test

import (
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/names"
)

func TestValid(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]bool{
		"a": true, "a-1": true, strings.Repeat("a", 63): true,
		"": false, "-a": false, "A": false, "a_b": false, "a/b": false, strings.Repeat("a", 64): false,
	} {
		if got := names.Valid(s); got != want {
			t.Errorf("Valid(%q) = %v", s, got)
		}
	}
}
