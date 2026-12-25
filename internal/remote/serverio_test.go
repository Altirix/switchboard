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
			var got []string

			err := eachLine(strings.NewReader(tc.in), func(line []byte) error {
				got = append(got, string(line))
				return nil
			})

			must(t, err)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("lines = %d %.40q, want %d %.40q", len(got), got, len(tc.want), tc.want)
			}
		})
	}
}

// A hostile server may write its longest lines while no stream takes them: the runner must not hold 256 of them.
func TestTheLinesThatWaitForAStreamHaveABound(t *testing.T) {
	t.Parallel()
	const size, lines = 1 << 20, 40
	s := newServerIO(nil, nil)
	go func() {
		for range lines {
			_ = s.put(make([]byte, size))
		}
		close(s.out)
	}()
	waitFor(t, "the queue to be full", func() bool { return len(s.out) >= maxLineBytes/size })

	got := 0
	for line := range s.out {
		if waiting := len(s.out) + 1; waiting > maxLineBytes/size {
			t.Fatalf("%d lines of 1 MiB wait, want at most %d", waiting, maxLineBytes/size)
		}
		got++
		s.took(line)
	}

	if got != lines {
		t.Fatalf("got %d lines, want %d", got, lines)
	}
}
