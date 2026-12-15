package gate

import "testing"

// FuzzCheck gives Check any ref, ids and path. Check must not panic, and must agree with mayPass.
// `go test` runs only the seeds below. The release fuzzes for minutes (docs/developer-guide.md).
func FuzzCheck(f *testing.F) {
	f.Add("refs/heads/agent/cloud-3f9a", tipA, tipB, true, "boards/main/x", int64(1), "00")
	f.Add("refs/heads/main", zero, tipB, false, "../x", int64(1<<21), "ABCDEF")
	f.Add("refs/tags/v1", tipA, zero, false, "/abs", int64(-1), "")
	f.Fuzz(func(t *testing.T, ref, oldID, newID string, ff bool, path string, size int64, sha string) {
		p := basePolicy()
		u := Update{
			Ref: ref, Old: oldID, New: newID, FastForward: ff,
			Paths: []string{path}, Blobs: []Blob{{Path: path, Size: size, SHA256: sha}},
		}
		r := Check(p, u)
		if (r == nil) != mayPass(p, u) {
			t.Fatalf("Check = %v, the rules say pass = %v", r, mayPass(p, u))
		}
	})
}
