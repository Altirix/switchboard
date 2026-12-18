package relay

import (
	"testing"

	"github.com/Altirix/switchboard/internal/gate"
)

// FuzzParseRaw gives parseRaw any output. It must not panic. Each path that it gives has an id, and each link is a
// path. `go test` runs only the seeds below.
func FuzzParseRaw(f *testing.F) {
	id := "1111111111111111111111111111111111111111"
	f.Add(":100644 120000 " + id + " " + id + " M\x00a\x00")
	f.Add("commit " + id + "\x00\x00::100644 100644 100644 " + id + " " + id + " " + id + " MM\x00a\x00commit " + id +
		"\x00\n:000000 100644 " + id + " " + id + " A\x00b\x00")
	f.Add(":::\x00")
	f.Add(":1 2 3 4 5\x00")
	f.Fuzz(func(t *testing.T, out string) {
		branch, commits, err := parseRaw(out)
		if err != nil {
			return
		}
		changes := []gate.Change{branch}
		for _, c := range commits {
			changes = append(changes, c.Change)
		}
		for _, c := range changes {
			for _, p := range c.Paths {
				if _, ok := c.IDs[p]; !ok {
					t.Fatalf("path %q has no id", p)
				}
			}
			for _, l := range c.Symlinks {
				if _, ok := c.IDs[l.Path]; !ok {
					t.Fatalf("link %q is not a path", l.Path)
				}
			}
		}
	})
}
