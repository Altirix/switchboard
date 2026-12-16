package gate

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

// sum gives a sha256 sum in hex, as git and the sample store give it.
func sum(i int) string { return fmt.Sprintf("%x", sha256.Sum256(fmt.Append(nil, i))) }

// BenchmarkCheck checks a large push that the gate allows, so that every path and blob is read.
func BenchmarkCheck(b *testing.B) {
	p := basePolicy()
	for i := range 50 {
		p.AllowedPaths = append(p.AllowedPaths, fmt.Sprintf("boards/b%02d/", i))
		p.DeniedPaths = append(p.DeniedPaths, fmt.Sprintf("boards/b%02d/locked/", i))
	}
	for i := range 200 {
		p.SampleHashes = append(p.SampleHashes, sum(i))
	}
	u := baseUpdate()
	u.Paths, u.Blobs = nil, nil
	for i := range 500 {
		path := fmt.Sprintf("boards/b%02d/f%03d.kicad_sch", i%50, i)
		u.Paths = append(u.Paths, path)
		if i%5 == 0 {
			u.Blobs = append(u.Blobs, Blob{Path: path, Size: small, SHA256: sum(1000 + i)})
		}
	}
	if r := Check(p, u); r != nil {
		b.Fatalf("Check = %+v, want nil", r)
	}
	b.ReportAllocs()
	for b.Loop() {
		Check(p, u)
	}
}
