package relay

import (
	"bufio"
	"io"
	"slices"
	"strings"
	"testing"
)

// readBatch takes only what cat-file --batch gives for the asked objects, whole.
func TestReadBatch(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		out  string
		want []string
		err  string
	}{
		"two objects":         {"a blob 3\nabc\nb blob 0\n\n", []string{"abc", ""}, ""},
		"content with lines":  {"a blob 9\nb blob 1\n\nb blob 1\nx\n", []string{"b blob 1\n", "x"}, ""},
		"another object":      {"b blob 3\nabc\n", nil, "unexpected"},
		"a missing object":    {"a missing\n", nil, "unexpected"},
		"a size of no number": {"a blob x\nabc\n", nil, "invalid syntax"},
		"no new line at last": {"a blob 3\nabc", nil, "does not have 3 bytes"},
		"output cut short":    {"a blob 3\nab", nil, "does not have 3 bytes"},
		"longer than said":    {"a blob 3\nabcd\n", nil, "does not have 3 bytes"},
		"no second object":    {"a blob 3\nabc\n", nil, "EOF"},
	} {
		var got []string
		err := readBatch(bufio.NewReader(strings.NewReader(tc.out)), []string{"a", "b"}, func(_ int, content io.Reader) error {
			b, err := io.ReadAll(content)
			got = append(got, string(b))
			return err
		})
		switch {
		case tc.err == "" && (err != nil || !slices.Equal(got, tc.want)):
			t.Errorf("%s: got %q, %v", name, got, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: err = %v, want %q", name, err, tc.err)
		}
	}
}
