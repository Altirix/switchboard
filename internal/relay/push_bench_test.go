package relay

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/Altirix/switchboard/internal/gitx"
)

// BenchmarkUpdate reads a new branch of 200 commits with 20 links, as the relay does for each push.
func BenchmarkUpdate(b *testing.B) {
	g := gitx.Git{}
	history := []commit{{ref: upstreamRefs + "main", ops: []string{file("README", "r")}}}
	for i := range 200 {
		c := commit{ref: sessionRefs + "agent/x", parents: []int{len(history)}, ops: []string{file(fmt.Sprintf("f%02d", i%20), strconv.Itoa(i))}}
		if i%10 == 0 {
			c.ops = append(c.ops, link(fmt.Sprintf("l%03d", i), "README"))
		}
		history = append(history, c)
	}
	dir, ids := importHistory(b, g, history)
	r := &Relay{git: g}
	ctx := context.Background()
	for b.Loop() {
		if _, _, err := r.update(ctx, dir, benchProject, "main", "agent/x", "", ids[len(history)]); err != nil {
			b.Fatal(err)
		}
	}
}
