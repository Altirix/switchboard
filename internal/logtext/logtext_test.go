package logtext

import "testing"

func TestClean(t *testing.T) {
	t.Parallel()
	if got := Clean("a\r\nlevel=ERROR b"); got != `a\r\nlevel=ERROR b` {
		t.Errorf("Clean = %q", got)
	}
}

func TestBound(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":                "",
		"abc":             "abc",
		"a\tb\x85c\u2066": "a b",
		"abc\u00e9":       "abc",
		"ab\u00e9":        "ab\u00e9",
		"\u200b\ufeffab":  " ",
	} {
		if got := Bound(in, 4); got != want {
			t.Errorf("Bound(%q, 4) = %q, want %q", in, got, want)
		}
	}
}
