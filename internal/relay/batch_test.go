package relay

import (
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gate"
)

// splitBatch reads only what cat-file --batch gave for the asked objects, and refuses output that does not match the
// sizes that git gave before.
func TestSplitBatch(t *testing.T) {
	t.Parallel()
	maxTarget := strings.Repeat("t", gate.MaxSymlinkTarget)
	for name, tc := range map[string]struct {
		out  string
		size int64
		want string
		ok   bool
	}{
		"a target":            {"a blob 3\nabc\n", 3, "abc", true},
		"an empty target":     {"a blob 0\n\n", 0, "", true},
		"the longest target":  {"a blob 4096\n" + maxTarget + "\n", gate.MaxSymlinkTarget, maxTarget, true},
		"another object":      {"b blob 3\nabc\n", 3, "", false},
		"a negative size":     {"a blob 3\nabc\n", -1, "", false},
		"a target too long":   {"a blob 4097\n" + maxTarget + "t\n", gate.MaxSymlinkTarget + 1, "", false},
		"no new line at last": {"a blob 3\nabc", 3, "", false},
		"output cut short":    {"a blob 3\nab", 3, "", false},
	} {
		got, err := splitBatch(tc.out, []string{"a"}, map[string]int64{"a": tc.size})
		if (err == nil) != tc.ok || got["a"] != tc.want {
			t.Errorf("%s: got %q, %v", name, got["a"], err)
		}
	}
}
