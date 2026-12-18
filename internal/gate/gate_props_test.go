package gate

import (
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// The property tests draw policies and updates from small alphabets, so that names and paths collide often.
// `go test` runs 100 cases. The release runs many more: -rapid.checks (docs/developer-guide.md).

func genName() *rapid.Generator[string] {
	return rapid.SampledFrom([]string{"main", "release", "agent/a", "agent/b", "agent/a+1", "agent/", "", "x"})
}

func genPath() *rapid.Generator[string] {
	parts := rapid.SampledFrom([]string{"a", "b", "ab", ".", "..", "", ".gitattributes"})
	return rapid.Custom(func(t *rapid.T) string {
		p := strings.Join(rapid.SliceOfN(parts, 1, 3).Draw(t, "parts"), "/")
		if rapid.Bool().Draw(t, "absolute") {
			p = "/" + p
		}
		return p
	})
}

func genID() *rapid.Generator[string] {
	return rapid.SampledFrom([]string{zero, tipA, tipB, strings.Repeat("0", 64), ""})
}

func genPolicy() *rapid.Generator[Policy] {
	return rapid.Custom(func(t *rapid.T) Policy {
		return Policy{
			Protected:     rapid.SliceOfN(genName(), 0, 3).Draw(t, "protected"),
			AllowedBranch: genName().Draw(t, "allowed"),
			AllowedPaths:  rapid.SliceOfN(rapid.Map(genPath(), func(p string) string { return p + "/" }), 0, 2).Draw(t, "folders"),
			MaxBlobSize:   rapid.Int64Range(-1, 64).Draw(t, "max"),
			SampleHashes:  rapid.SliceOfN(rapid.SampledFrom([]string{"aa", "AA", "bb"}), 0, 2).Draw(t, "samples"),
		}
	})
}

func genUpdate() *rapid.Generator[Update] {
	return rapid.Custom(func(t *rapid.T) Update {
		ref := genName().Draw(t, "branch")
		if rapid.Bool().Draw(t, "full") {
			ref = branchRefPrefix + ref
		}
		paths := rapid.SliceOfN(genPath(), 0, 3).Draw(t, "paths")
		blobs := make([]Blob, 0, len(paths))
		for _, p := range paths {
			blobs = append(blobs, Blob{
				Path:   p,
				Size:   rapid.Int64Range(0, DefaultMaxBlobSize+1).Draw(t, "size"),
				SHA256: rapid.SampledFrom([]string{"aa", "bb", "cc"}).Draw(t, "sha"),
			})
		}
		var commits []Commit
		for range rapid.IntRange(0, 3).Draw(t, "commits") {
			commits = append(commits, Commit{ID: tipA, Change: Change{Paths: rapid.SliceOfN(genPath(), 0, 2).Draw(t, "commit paths")}})
		}
		return Update{
			Ref: ref, Old: genID().Draw(t, "old"), New: genID().Draw(t, "new"),
			FastForward: rapid.Bool().Draw(t, "ff"), Change: Change{Paths: paths}, Blobs: blobs,
			Commits: commits, MaxCommits: rapid.IntRange(-1, 3).Draw(t, "max commits"),
		}
	})
}

// mayPass restates every rule of section 8.3 on its own, as a second opinion on Check.
func mayPass(p Policy, u Update) bool {
	branch := strings.TrimPrefix(u.Ref, branchRefPrefix)
	limit := p.MaxBlobSize
	if limit <= 0 {
		limit = DefaultMaxBlobSize
	}
	ok := strings.HasPrefix(u.Ref, branchRefPrefix) && branch != "" && branch == p.AllowedBranch &&
		!slices.Contains(p.Protected, branch) && !isZeroID(u.New) && (isZeroID(u.Old) || u.FastForward)
	maxCommits := u.MaxCommits
	if maxCommits <= 0 {
		maxCommits = DefaultMaxCommits
	}
	ok = ok && len(u.Commits) <= maxCommits
	changed := slices.Clone(u.Paths)
	for _, c := range u.Commits {
		changed = append(changed, c.Paths...)
	}
	for _, path := range changed {
		ok = ok && validPath(path) && Covered(p.AllowedPaths, path)
	}
	for _, b := range u.Blobs {
		ok = ok && b.Size <= limit && !slices.ContainsFunc(p.SampleHashes, func(h string) bool {
			return strings.EqualFold(h, b.SHA256)
		})
	}
	return ok
}

func TestCheckAgreesWithTheRules(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		p, u := genPolicy().Draw(t, "policy"), genUpdate().Draw(t, "update")
		if got, want := Check(p, u) == nil, mayPass(p, u); got != want {
			t.Fatalf("Check passed = %v, the rules say %v", got, want)
		}
	})
}

// genPassing builds a policy and an update that follows every rule, from the rules' side.
func genPassing(t *rapid.T) (Policy, Update) {
	folders := rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"a/", "b/", "a/b/"}), 1, 3, rapid.ID).Draw(t, "folders")
	p := Policy{
		Protected:     []string{"main", "release"},
		AllowedBranch: rapid.SampledFrom([]string{"agent/a", "agent/b+1"}).Draw(t, "allowed"),
		AllowedPaths:  folders,
		MaxBlobSize:   rapid.Int64Range(1, 64).Draw(t, "max"),
		SampleHashes:  []string{"AA"},
	}
	u := Update{Ref: branchRefPrefix + p.AllowedBranch, Old: zero, New: tipB}
	if rapid.Bool().Draw(t, "existing") {
		u.Old, u.FastForward = tipA, true
	}
	for range rapid.IntRange(0, 4).Draw(t, "files") {
		path := rapid.SampledFrom(folders).Draw(t, "folder") + rapid.SampledFrom([]string{"x", "y/z"}).Draw(t, "file")
		u.Paths = append(u.Paths, path)
		u.Commits = append(u.Commits, Commit{ID: tipB, Change: Change{Paths: []string{path}}})
		u.Blobs = append(u.Blobs, Blob{Path: path, Size: rapid.Int64Range(0, p.MaxBlobSize).Draw(t, "size"), SHA256: "bb"})
	}
	return p, u
}

func TestPushBuiltToTheRulesPasses(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		p, u := genPassing(t)
		if err := p.Validate(); err != nil {
			t.Fatalf("policy: %v", err)
		}
		if r := Check(p, u); r != nil {
			t.Fatalf("refused: %v", r)
		}
		if len(u.Paths) == 0 {
			return
		}
		drop := rapid.IntRange(0, len(u.Paths)-1).Draw(t, "drop")
		u.Paths = slices.Delete(slices.Clone(u.Paths), drop, drop+1)
		u.Blobs = slices.Delete(slices.Clone(u.Blobs), drop, drop+1)
		if r := Check(p, u); r != nil {
			t.Fatalf("a smaller push was refused: %v", r)
		}
	})
}

func TestRefusalIsNeverSilent(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		if r := Check(genPolicy().Draw(t, "policy"), genUpdate().Draw(t, "update")); r != nil &&
			(r.Reason == "" || r.Detail == "") {
			t.Fatalf("refusal without a reason or detail: %#v", r)
		}
	})
}
