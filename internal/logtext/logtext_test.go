package logtext

import "testing"

func TestClean(t *testing.T) {
	t.Parallel()
	if got := Clean("a\r\nlevel=ERROR b"); got != `a\r\nlevel=ERROR b` {
		t.Errorf("Clean = %q", got)
	}
}
