package gate

import "testing"

// FuzzCheck gives Check any ref, ids, path and path of one commit. Check must not panic, and must agree with mayPass.
// `go test` runs only the seeds below. The release fuzzes for minutes (docs/developer-guide.md).
func FuzzCheck(f *testing.F) {
	f.Add("refs/heads/agent/cloud-3f9a", tipA, tipB, true, "boards/main/x", int64(1), "00", "boards/main/y")
	f.Add("refs/heads/main", zero, tipB, false, "../x", int64(1<<21), "ABCDEF", "")
	f.Add("refs/tags/v1", tipA, zero, false, "/abs", int64(-1), "", "boards/power/x")
	f.Fuzz(func(t *testing.T, ref, oldID, newID string, ff bool, path string, size int64, sha, commitPath string) {
		p := basePolicy()
		u := Update{
			Ref: ref, Old: oldID, New: newID, FastForward: ff,
			Change: Change{Paths: []string{path}}, Blobs: []Blob{{Path: path, Size: size, SHA256: sha}},
			Commits: []Commit{{ID: newID, Change: Change{Paths: []string{commitPath}}}},
		}
		r := Check(p, u)
		if (r == nil) != mayPass(p, u) {
			t.Fatalf("Check = %v, the rules say pass = %v", r, mayPass(p, u))
		}
	})
}
