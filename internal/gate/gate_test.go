package gate

import (
	"strings"
	"testing"
)

const (
	zero  = "0000000000000000000000000000000000000000"
	tipA  = "1111111111111111111111111111111111111111"
	tipB  = "2222222222222222222222222222222222222222"
	small = 1024
)

func basePolicy() Policy {
	return Policy{
		Protected:     []string{"main", "release"},
		AllowedBranch: "agent/cloud-3f9a",
		AllowedPaths:  []string{"boards/main/", "evidence/cloud-3f9a/", ".gitattributes"},
		MaxBlobSize:   small,
		SampleHashes:  []string{"ABCDEF"},
	}
}

func baseUpdate() Update {
	return Update{
		Ref:         "refs/heads/agent/cloud-3f9a",
		Old:         tipA,
		New:         tipB,
		FastForward: true,
		Paths:       []string{"boards/main/main.kicad_pcb", ".gitattributes"},
		Blobs:       []Blob{{Path: "boards/main/main.kicad_pcb", Size: small, SHA256: "0123"}},
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		policy func(*Policy)
		update func(*Update)
		want   Reason
	}{
		{name: "fast-forward inside the claim passes"},
		{name: "create of the allowed branch passes", update: func(u *Update) { u.Old = zero; u.FastForward = false }},
		{name: "sha256 object ids work", update: func(u *Update) { u.Old = strings.Repeat("0", 64) }},
		{name: "a tag is refused", update: func(u *Update) { u.Ref = "refs/tags/v1" }, want: NotBranch},
		{name: "a bare refs/heads/ is refused", update: func(u *Update) { u.Ref = "refs/heads/" }, want: NotBranch},
		{name: "a short ref name is refused", update: func(u *Update) { u.Ref = "agent/cloud-3f9a" }, want: NotBranch},
		{name: "main is refused", update: func(u *Update) { u.Ref = "refs/heads/main" }, want: Protected},
		{
			name:   "protected comes before delete",
			update: func(u *Update) { u.Ref = "refs/heads/release"; u.New = zero },
			want:   Protected,
		},
		{name: "a delete is refused", update: func(u *Update) { u.New = zero }, want: Delete},
		{name: "a rewrite is refused", update: func(u *Update) { u.FastForward = false }, want: NonFastForward},
		{
			name:   "another session's branch is refused",
			update: func(u *Update) { u.Ref = "refs/heads/agent/codex-81c2" },
			want:   WrongBranch,
		},
		{
			name:   "a branch that only starts like the allowed one is refused",
			update: func(u *Update) { u.Ref = "refs/heads/agent/cloud-3f9a+77d0" },
			want:   WrongBranch,
		},
		{name: "a path outside the claim is refused", update: func(u *Update) { u.Paths = []string{"boards/power/p.kicad_pcb"} }, want: PathNotAllowed},
		{name: "a folder name without its slash is refused", update: func(u *Update) { u.Paths = []string{"boards/main"} }, want: PathNotAllowed},
		{name: "a sibling folder with the same prefix is refused", update: func(u *Update) { u.Paths = []string{"boards/main2/x"} }, want: PathNotAllowed},
		{name: "a file entry does not allow a folder below it", update: func(u *Update) { u.Paths = []string{".gitattributes/x"} }, want: PathNotAllowed},
		{
			name:   "a denied path is refused with all paths allowed",
			policy: func(p *Policy) { p.AllPaths = true; p.DeniedPaths = []string{"boards/power/"} },
			update: func(u *Update) { u.Paths = []string{"x", "boards/power/p.kicad_pcb"} },
			want:   PathNotAllowed,
		},
		{
			name:   "a denied path wins over an allowed one",
			policy: func(p *Policy) { p.DeniedPaths = []string{".gitattributes"} },
			want:   PathNotAllowed,
		},
		{
			name:   "a path next to a denied folder passes",
			policy: func(p *Policy) { p.AllPaths = true; p.DeniedPaths = []string{"boards/power/"} },
			update: func(u *Update) { u.Paths = []string{"boards/power2/x", "boards/power"} },
		},
		{
			name: "a denied shared file passes with the published content",
			policy: func(p *Policy) {
				p.AllPaths, p.DeniedPaths, p.Shared = true, []string{"interfaces/"}, map[string]string{"interfaces/a.yaml": "AB12"}
			},
			update: func(u *Update) {
				u.Paths, u.IDs = []string{"interfaces/a.yaml"}, map[string]string{"interfaces/a.yaml": "ab12"}
			},
		},
		{
			name: "a denied shared file with other content is refused",
			policy: func(p *Policy) {
				p.AllPaths, p.DeniedPaths, p.Shared = true, []string{"interfaces/"}, map[string]string{"interfaces/a.yaml": "ab12"}
			},
			update: func(u *Update) {
				u.Paths, u.IDs = []string{"interfaces/a.yaml"}, map[string]string{"interfaces/a.yaml": "cd34"}
			},
			want: PathNotAllowed,
		},
		{
			name:   "an empty published id allows nothing",
			policy: func(p *Policy) { p.DeniedPaths, p.Shared = []string{"x"}, map[string]string{"x": ""} },
			update: func(u *Update) { u.Paths = []string{"x"} },
			want:   PathNotAllowed,
		},
		{name: "a path that climbs out is refused", update: func(u *Update) { u.Paths = []string{"boards/main/../../secrets"} }, want: BadPath},
		{name: "an absolute path is refused", update: func(u *Update) { u.Paths = []string{"/etc/passwd"} }, want: BadPath},
		{name: "a path of dot-dot is refused", update: func(u *Update) { u.Paths = []string{"../x"} }, want: BadPath},
		{name: "an empty path is refused", update: func(u *Update) { u.Paths = []string{""} }, want: BadPath},
		{name: "a path of one dot is refused", update: func(u *Update) { u.Paths = []string{"."} }, want: BadPath},
		{name: "a blob over the limit is refused", update: func(u *Update) { u.Blobs[0].Size = small + 1 }, want: BlobTooLarge},
		{
			name:   "the default limit is 1 MiB",
			policy: func(p *Policy) { p.MaxBlobSize = 0 },
			update: func(u *Update) { u.Blobs[0].Size = DefaultMaxBlobSize + 1 },
			want:   BlobTooLarge,
		},
		{
			name:   "a blob of exactly 1 MiB passes with the default limit",
			policy: func(p *Policy) { p.MaxBlobSize = 0 },
			update: func(u *Update) { u.Blobs[0].Size = DefaultMaxBlobSize },
		},
		{name: "a sample is refused, whatever the case of its hash", update: func(u *Update) { u.Blobs[0].SHA256 = "abcdef" }, want: BlobIsSample},
		{name: "no paths and no blobs pass", update: func(u *Update) { u.Paths = nil; u.Blobs = nil }},
		{name: "a link inside the tree passes", update: func(u *Update) { u.Symlinks = []Symlink{{"boards/main/l", "x/y.txt", 7}} }},
		{name: "a link with dots in a name passes", update: func(u *Update) { u.Symlinks = []Symlink{{"boards/main/l", "..x/y..", 7}} }},
		{name: "an absolute link is refused", update: func(u *Update) { u.Symlinks = []Symlink{{"boards/main/l", "/etc/passwd", 11}} }, want: BadSymlink},
		{name: "a link that climbs is refused", update: func(u *Update) { u.Symlinks = []Symlink{{"boards/main/l", "a/../../x", 9}} }, want: BadSymlink},
		{name: "a link to the parent is refused", update: func(u *Update) { u.Symlinks = []Symlink{{"boards/main/l", "..", 2}} }, want: BadSymlink},
		{name: "an empty link is refused", update: func(u *Update) { u.Symlinks = []Symlink{{"boards/main/l", "", 0}} }, want: BadSymlink},
		{
			name: "a link of the longest size passes",
			update: func(u *Update) {
				u.Symlinks = []Symlink{{"l", strings.Repeat("a", MaxSymlinkTarget), MaxSymlinkTarget}}
			},
		},
		{name: "a link over the size is refused", update: func(u *Update) { u.Symlinks = []Symlink{{"l", "", MaxSymlinkTarget + 1}} }, want: BadSymlink},
		{
			name:   "a bad link comes after a bad path",
			update: func(u *Update) { u.Paths = []string{"/x"}; u.Symlinks = []Symlink{{"l", "/", 1}} },
			want:   BadPath,
		},
		{
			name:   "a bad link comes before a large blob",
			update: func(u *Update) { u.Blobs[0].Size = small + 1; u.Symlinks = []Symlink{{"l", "/", 1}} },
			want:   BadSymlink,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, u := basePolicy(), baseUpdate()
			if tt.policy != nil {
				tt.policy(&p)
			}
			if tt.update != nil {
				tt.update(&u)
			}
			assertReason(t, Check(p, u), tt.want)
		})
	}
}

func TestRefusalString(t *testing.T) {
	t.Parallel()
	err := (&Refusal{Reason: Delete, Detail: "branch \"x\" may not be deleted"}).String()
	if err != `push refused (delete): branch "x" may not be deleted` {
		t.Fatalf("String() = %q", err)
	}
}

func TestPolicyValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		policy func(*Policy)
		ok     bool
	}{
		{name: "the base policy is valid", ok: true},
		{name: "a branch outside agent/ is invalid", policy: func(p *Policy) { p.AllowedBranch = "feature/x" }},
		{name: "agent/ alone is invalid", policy: func(p *Policy) { p.AllowedBranch = AgentPrefix }},
		{name: "a protected allowed branch is invalid", policy: func(p *Policy) { p.Protected = append(p.Protected, p.AllowedBranch) }},
		{name: "an allowed path that climbs out is invalid", policy: func(p *Policy) { p.AllowedPaths = []string{"../"} }},
		{name: "an empty allowed path is invalid", policy: func(p *Policy) { p.AllowedPaths = []string{"/"} }},
		{name: "a denied path that climbs out is invalid", policy: func(p *Policy) { p.DeniedPaths = []string{"../"} }},
		{name: "a clean denied folder is valid", policy: func(p *Policy) { p.DeniedPaths = []string{"boards/power/", "x"} }, ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := basePolicy()
			if tt.policy != nil {
				tt.policy(&p)
			}
			if err := p.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v, want ok %v", err, tt.ok)
			}
		})
	}
}

func assertReason(t *testing.T, got *Refusal, want Reason) {
	t.Helper()
	switch {
	case got == nil && want != "":
		t.Fatalf("Check passed, want refusal %q", want)
	case got != nil && got.Reason != want:
		t.Fatalf("Check refused with %q (%s), want %q", got.Reason, got.Detail, want)
	}
}

func TestValidBranch(t *testing.T) {
	t.Parallel()
	for b, want := range map[string]bool{
		"main": true, "agent/x": true, "a.b": true, "a@b": true, "agent/shared+abc": true, strings.Repeat("x", 200): true,
		"": false, strings.Repeat("x", 201): false, "-x": false, "/x": false, "x/": false, "x.": false, "x.lock": false,
		"a..b": false, "a//b": false, "a@{b": false, "@": false, "a b": false, "a\x7f": false, "a\tb": false,
		"a~b": false, "a^b": false, "a:b": false, "a?b": false, "a*b": false, "a[b": false, "a\\b": false,
		"a/.b": false, ".a": false, "a!b": true, "agent/x.lock/y": false, "agent/x.locks/y": true,
	} {
		if got := ValidBranch(b); got != want {
			t.Errorf("ValidBranch(%q) = %v, want %v", b, got, want)
		}
	}
}

// foldEqual gives the answer of strings.EqualFold for every pair of ASCII characters.
func TestFoldEqualOnAllASCII(t *testing.T) {
	t.Parallel()
	for a := range 128 {
		for b := range 128 {
			x, y := string(rune(a))+"0", string(rune(b))+"0"
			if got, want := foldEqual(x, y), strings.EqualFold(x, y); got != want {
				t.Errorf("foldEqual(%q, %q) = %v, want %v", x, y, got, want)
			}
		}
	}
}
