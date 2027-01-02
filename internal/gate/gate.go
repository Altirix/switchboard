// Package gate decides whether one ref update may pass the push gate (docs/design.md, section 8.3).
//
// The package is pure: no I/O, no clock, no randomness. The caller reads the refs, the changed paths and the
// blobs from git, and gives them to Check.
package gate

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"
)

// DefaultMaxBlobSize is the blob size limit when a Policy sets none: 1 MiB (docs/design.md, section 12.8).
const DefaultMaxBlobSize int64 = 1 << 20

// DefaultMaxCommits is the commit limit of an update that sets none.
const DefaultMaxCommits = 1000

// AgentPrefix is the only branch prefix that sessions may push (docs/design.md, section 8.5).
const AgentPrefix = "agent/"

const branchRefPrefix = "refs/heads/"

// MaxBranchLen is the longest branch name in bytes that ValidBranch accepts.
const MaxBranchLen = 200

// Reason names the rule that refused an update.
type Reason string

// The reasons, in the order that Check tests them.
const (
	NotBranch      Reason = "not-branch"
	Protected      Reason = "protected"
	Delete         Reason = "delete"
	NonFastForward Reason = "non-fast-forward"
	WrongBranch    Reason = "wrong-branch"
	TooManyCommits Reason = "too-many-commits"
	BadPath        Reason = "bad-path"
	PathNotAllowed Reason = "path-not-allowed"
	InfraPath      Reason = "infra-path"
	Gitlink        Reason = "gitlink"
	BadSymlink     Reason = "bad-symlink"
	BlobTooLarge   Reason = "blob-too-large"
	BlobIsSample   Reason = "blob-is-sample"
)

// Policy holds what one session may push.
type Policy struct {
	// Protected lists branch names, without "refs/heads/", that nobody may push through the gate.
	Protected []string `json:"protected"`
	// AllowedBranch is the one branch this session may push, without "refs/heads/".
	AllowedBranch string `json:"allowedBranch"`
	// AllowedPaths lists the paths this session may change. An entry that ends in "/" allows the folder and
	// everything below it. Any other entry allows that one file.
	AllowedPaths []string `json:"allowedPaths,omitempty"`
	// AllPaths allows every clean path, for a project without units. AllowedPaths is then not read.
	AllPaths bool `json:"allPaths,omitempty"`
	// DeniedPaths lists paths of units that this branch does not hold, in the form of AllowedPaths. It applies
	// with AllPaths too.
	DeniedPaths []string `json:"deniedPaths,omitempty"`
	// HeldPaths lists the paths of the units that this branch holds. A path is denied when the longest entry of
	// DeniedPaths that covers it is at least as long as the longest entry of HeldPaths that does. So a unit that the
	// branch holds inside a unit that it does not hold, such as a sheet in a board folder, stays open to it. This is
	// the rule of units.Owner.
	HeldPaths []string `json:"heldPaths,omitempty"`
	// MaxBlobSize is the largest blob in bytes. Zero or less means DefaultMaxBlobSize.
	MaxBlobSize int64 `json:"maxBlobSize,omitempty"`
	// SampleHashes lists the sha256 sums, in hex, of the registered samples. A blob with one of these sums is refused.
	SampleHashes []string `json:"sampleHashes,omitempty"`
	// Shared maps a file of a shared unit to the object id of its published version (docs/design.md, section 9.3).
	// A path in DeniedPaths may change to exactly this content: a session that holds a unit that needs the shared unit
	// may take the owner's version.
	Shared map[string]string `json:"shared,omitempty"`
}

// Update is one ref update of a push, with what git says about it.
type Update struct {
	// Ref is the full ref name, such as "refs/heads/agent/cloud-3f9a".
	Ref string
	// Old and New are object ids. An id of only zeros means that the ref does not exist on that side.
	Old, New string
	// FastForward is true when New descends from Old. The caller asks git. It is not read when Old is zero.
	FastForward bool
	// Change is what the whole branch changes itself. For a new branch, it is the change from where the branch left its
	// base. For a branch that the remote has, it is the change from Old, without the paths that a merge of the base
	// brought, and with the paths where a merge left the base's own change out.
	Change
	// Commits lists every commit that the push brings, each with its own change. A path that a commit changes and a
	// later commit changes back is not in the branch's change, but it is in the history that the remote gets.
	Commits []Commit
	// MaxCommits is the most commits that may pass. Zero or less means DefaultMaxCommits. The caller gives at most
	// one commit more than the limit.
	MaxCommits int
	// Blobs lists every new blob that the push brings.
	Blobs []Blob
}

// Change is what one diff changes.
type Change struct {
	// Paths lists every changed path.
	Paths []string
	// IDs gives the object id of each changed path after the change. A deleted path has an id of only zeros.
	IDs map[string]string
	// Symlinks lists every symbolic link that is new or changed, with its target.
	Symlinks []Symlink
	// Gitlinks lists every path that becomes a submodule's commit.
	Gitlinks []string
}

// Commit is one commit of a push. Its change is against its parent. The change of a merge holds only the paths
// whose content differs from every parent, as in git's combined diff: a path that is the same as in one parent
// takes that parent's content, which the gate checks with that parent or which the remote has.
type Commit struct {
	ID string
	Change
}

// Symlink is one symbolic link of a push: its path in the tree, and the target that its blob holds. Size is the
// blob's size. The caller reads Target only when Size is at most MaxSymlinkTarget.
type Symlink struct {
	Path, Target string
	Size         int64
}

// MaxSymlinkTarget is the longest link target in bytes, as PATH_MAX on Linux.
const MaxSymlinkTarget = 4096

// Blob is one blob that a push brings.
type Blob struct {
	Path   string
	Size   int64
	SHA256 string
}

// Refusal says why the gate refused an update.
type Refusal struct {
	Reason Reason
	Detail string
}

func (r *Refusal) String() string {
	return fmt.Sprintf("push refused (%s): %s", r.Reason, r.Detail)
}

// Validate reports a policy that the gateway must never give a session.
func (p Policy) Validate() error {
	if !strings.HasPrefix(p.AllowedBranch, AgentPrefix) || len(p.AllowedBranch) == len(AgentPrefix) {
		return fmt.Errorf("allowed branch %q is not under %q", p.AllowedBranch, AgentPrefix)
	}
	if slices.Contains(p.Protected, p.AllowedBranch) {
		return fmt.Errorf("allowed branch %q is protected", p.AllowedBranch)
	}
	for i, entries := range [][]string{p.AllowedPaths, p.DeniedPaths, p.HeldPaths} {
		if j := slices.IndexFunc(entries, func(e string) bool { return !ValidEntry(e) }); j >= 0 {
			return fmt.Errorf("%s path %q is not a clean relative path", []string{"allowed", "denied", "held"}[i], entries[j])
		}
	}
	return nil
}

// Check applies the gate rules to one update, in the order of docs/design.md, section 8.3.
// It returns nil when the update may pass, or the first rule that refuses it.
func Check(p Policy, u Update) *Refusal {
	if r := checkRef(p, u); r != nil {
		return r
	}
	if limit := cmp.Or(max(u.MaxCommits, 0), DefaultMaxCommits); len(u.Commits) > limit {
		return &Refusal{TooManyCommits, fmt.Sprintf("the push brings more than %d new commits", limit)}
	}
	if r := checkChange(p, u.Change); r != nil {
		return r
	}
	for _, c := range u.Commits {
		if r := checkChange(p, c.Change); r != nil {
			r.Detail = fmt.Sprintf("commit %s: %s", c.ID, r.Detail)
			return r
		}
	}
	return checkBlobs(p, u.Blobs)
}

func checkChange(p Policy, c Change) *Refusal {
	if r := checkPaths(p, c); r != nil {
		return r
	}
	if len(c.Gitlinks) > 0 {
		return &Refusal{Gitlink, fmt.Sprintf("%q is a submodule: no session may add or change one", c.Gitlinks[0])}
	}
	return checkSymlinks(c.Symlinks)
}

// infraPaths are the repository's own machinery: its CI, its code owners and its submodules. A change there runs
// with the rights of the remote, outside every claim. So no policy allows one: the gate checks them before the
// policy, in lower case, as a remote on a case-insensitive file system reads them.
var infraPaths = []string{".github/", ".gitlab-ci.yml", ".gitmodules"}

// IsInfra reports whether a path is in infraPaths. A file or a link in place of a folder counts too.
func IsInfra(path string) bool {
	path = strings.ToLower(path)
	return Covered(infraPaths, path) || slices.Contains(infraPaths, path+"/")
}

func checkRef(p Policy, u Update) *Refusal {
	branch, ok := strings.CutPrefix(u.Ref, branchRefPrefix)
	if !ok || branch == "" {
		return &Refusal{NotBranch, fmt.Sprintf("%q is not a branch", u.Ref)}
	}
	if slices.Contains(p.Protected, branch) {
		return &Refusal{Protected, fmt.Sprintf("branch %q is protected", branch)}
	}
	if isZeroID(u.New) {
		return &Refusal{Delete, fmt.Sprintf("branch %q may not be deleted", branch)}
	}
	if !isZeroID(u.Old) && !u.FastForward {
		return &Refusal{NonFastForward, fmt.Sprintf("branch %q may only move forward", branch)}
	}
	if branch != p.AllowedBranch {
		return &Refusal{WrongBranch, fmt.Sprintf("this session may push %q, not %q", p.AllowedBranch, branch)}
	}
	return nil
}

func checkPaths(p Policy, u Change) *Refusal {
	for _, changed := range u.Paths {
		if !validPath(changed) {
			return &Refusal{BadPath, fmt.Sprintf("%q is not a clean relative path", changed)}
		}
		if IsInfra(changed) {
			return &Refusal{InfraPath, fmt.Sprintf("%q is the repository's own machinery: no session may change it", changed)}
		}
		if id, ok := p.Shared[changed]; ok && id != "" && strings.EqualFold(id, u.IDs[changed]) {
			continue
		}
		if p.denies(changed) {
			return &Refusal{PathNotAllowed, fmt.Sprintf("%q is in a unit that this branch does not hold", changed)}
		}
		if !p.AllPaths && !Covered(p.AllowedPaths, changed) {
			return &Refusal{PathNotAllowed, fmt.Sprintf("%q is outside this session's claim", changed)}
		}
	}
	return nil
}

// denies reports whether DeniedPaths decides a path, by the rule of HeldPaths.
func (p Policy) denies(path string) bool {
	d := Longest(p.DeniedPaths, path)
	return d >= 0 && d >= Longest(p.HeldPaths, path)
}

// Longest gives the length of the longest entry that covers a path, or -1 when none does.
func Longest(entries []string, path string) int {
	n := -1
	for _, e := range entries {
		if len(e) > n && Covered([]string{e}, path) {
			n = len(e)
		}
	}
	return n
}

// checkSymlinks refuses a link whose target is absolute or has a ".." part. A clone with core.symlinks could then
// read or write outside its tree.
func checkSymlinks(links []Symlink) *Refusal {
	for _, l := range links {
		if l.Size > MaxSymlinkTarget {
			return &Refusal{BadSymlink, fmt.Sprintf("%q has a target of %d bytes, the limit is %d", l.Path, l.Size, MaxSymlinkTarget)}
		}
		if l.Target == "" || strings.HasPrefix(l.Target, "/") || slices.Contains(strings.Split(l.Target, "/"), "..") {
			return &Refusal{BadSymlink, fmt.Sprintf("%q links to %q, outside the tree", l.Path, l.Target)}
		}
	}
	return nil
}

func checkBlobs(p Policy, blobs []Blob) *Refusal {
	limit := p.MaxBlobSize
	if limit <= 0 {
		limit = DefaultMaxBlobSize
	}
	for _, b := range blobs {
		if b.Size > limit {
			return &Refusal{BlobTooLarge, fmt.Sprintf("%q is %d bytes, the limit is %d", b.Path, b.Size, limit)}
		}
		if slices.ContainsFunc(p.SampleHashes, func(h string) bool { return strings.EqualFold(h, b.SHA256) }) {
			return &Refusal{BlobIsSample, fmt.Sprintf("%q is a registered sample", b.Path)}
		}
	}
	return nil
}

// Covered reports whether a path is in a list of entries. An entry that ends in "/" covers the folder and everything
// below it. Any other entry covers that one file.
func Covered(entries []string, changed string) bool {
	return slices.ContainsFunc(entries, func(e string) bool {
		return e == changed || strings.HasSuffix(e, "/") && strings.HasPrefix(changed, e)
	})
}

// ValidEntry reports whether e may be an entry of AllowedPaths or DeniedPaths: a clean relative path, with a "/" at
// the end for a folder.
func ValidEntry(e string) bool { return validPath(strings.TrimSuffix(e, "/")) }

// validPath accepts a path as git writes it: relative, with no empty, "." or ".." part.
func validPath(p string) bool {
	return p != "" && p != "." && !strings.HasPrefix(p, "/") && path.Clean(p) == p && p != ".." &&
		!strings.HasPrefix(p, "../")
}

// isZeroID reports an object id of only zeros, which git uses for a ref that does not exist.
func isZeroID(id string) bool {
	return id != "" && strings.Trim(id, "0") == ""
}

// ValidBranch accepts a plain branch name, without "refs/heads/": the rules of git check-ref-format, made stricter so a name is also
// safe as a single command argument.
func ValidBranch(b string) bool {
	if b == "" || len(b) > MaxBranchLen || strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") ||
		strings.HasSuffix(b, ".") || strings.HasSuffix(b, ".lock") || strings.Contains(b, ".lock/") || strings.Contains(b, "..") ||
		strings.Contains(b, "//") || strings.Contains(b, "@{") || b == "@" ||
		strings.HasPrefix(b, ".") || strings.Contains(b, "/.") { // No part may start with a dot.
		return false
	}
	for _, r := range b {
		if r <= ' ' || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	return true
}
