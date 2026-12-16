package jsonrpc

import "testing"

// TestPlainIDTakesTheCommonIDs checks which ids take the fast path. An id outside it still gets the right key from a
// decode, so only this test sees a fast path that is too narrow.
func TestPlainIDTakesTheCommonIDs(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]bool{
		`0`: true, `9`: true, `-17`: true, `123456789012345`: true, `""`: true, `" "`: true, `"~"`: true,
		`"call-17"`:        true,
		`1234567890123456`: false, `01`: false, `-`: false, ``: false, `1/`: false, `1:`: false, `1.0`: false,
		`"` + "\x1f" + `"`: false, `"` + "\x7f" + `"`: false, `"a\\nb"`: false, `"a"b"`: false, `"`: false,
		`x"`: false, `"x`: false, `"é"`: false, `null`: false,
	} {
		if _, got := plainID([]byte(id)); got != want {
			t.Errorf("plainID(%q) takes the fast path: %v, want %v", id, got, want)
		}
	}
}
