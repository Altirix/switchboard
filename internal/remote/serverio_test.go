package remote

import (
	"slices"
	"strings"
	"testing"
)

func TestServerOutputIsPassedOnLineByLine(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("l", 200<<10) + "\n"
	tooLong := strings.Repeat("x", maxLineBytes+1) + "tail\n"
	atLimit := strings.Repeat("m", maxLineBytes-1) + "\n"
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"short lines", "one\ntwo\n", []string{"one\n", "two\n"}},
		{"a line longer than the buffer", long + "next\n", []string{long, "next\n"}},
		{"a line at the limit", atLimit, []string{atLimit}},
		{"a line over the limit goes, all of it", "before\n" + tooLong + "after\n", []string{"before\n", "after\n"}},
		{"a line without its end", "done\npartial", []string{"done\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := make(chan []byte, 8)

			readLines(strings.NewReader(tc.in), out)

			var got []string
			for l := range out {
				got = append(got, string(l))
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("lines = %d %.40q, want %d %.40q", len(got), got, len(tc.want), tc.want)
			}
		})
	}
}
