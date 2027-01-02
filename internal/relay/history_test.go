package relay

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// commit is one commit of a history that importHistory writes. Its mark is its index in the history plus one.
type commit struct {
	// ref is the ref that the commit moves.
	ref string
	// parents are the marks of the parents, first parent first. A commit without one is a root.
	parents []int
	// ops are the fast-import file commands of the commit, from file, link and del.
	ops []string
}

func file(path, content string) string {
	return fmt.Sprintf("M 100644 inline %s\ndata %d\n%s", path, len(content), content)
}

func link(path, target string) string {
	return fmt.Sprintf("M 120000 inline %s\ndata %d\n%s", path, len(target), target)
}

func del(path string) string { return "D " + path }

// importHistory makes a bare repository in a new folder with the history, and gives the folder and the id of each
// commit, by mark.
func importHistory(tb testing.TB, g gitx.Git, history []commit) (string, map[int]string) {
	tb.Helper()
	ctx := context.Background()
	dir := filepath.Join(tb.TempDir(), "repo.git")
	if err := gitx.EnsureBare(ctx, g, dir); err != nil {
		tb.Fatal(err)
	}
	var b strings.Builder
	for i, c := range history {
		if len(c.parents) == 0 {
			// Without a reset, fast-import takes the ref's tip as the parent of a root commit.
			fmt.Fprintf(&b, "reset %s\n", c.ref)
		}
		fmt.Fprintf(&b, "commit %s\nmark :%d\ncommitter t <t@localhost> %d +0000\ndata 1\nc\n", c.ref, i+1, 1700000000+i)
		for j, p := range c.parents {
			fmt.Fprintf(&b, "%s :%d\n", map[bool]string{true: "from", false: "merge"}[j == 0], p)
		}
		for _, op := range c.ops {
			b.WriteString(op + "\n")
		}
		b.WriteString("\n")
	}
	for i := range history {
		fmt.Fprintf(&b, "get-mark :%d\n", i+1)
	}
	// get-mark writes each commit's id to standard output.
	out, err := g.RunInput(ctx, dir, nil, strings.NewReader(b.String()), "fast-import", "--quiet")
	if err != nil {
		tb.Fatal(err)
	}
	ids := map[int]string{}
	for i, line := range strings.Fields(out) {
		ids[i+1] = line
	}
	return dir, ids
}

// benchProject is the project of the push tests: its base branch is main.
var benchProject = relayapi.Project{Name: "app", BaseBranch: "main"}

// checkHistory imports the history, reads the push of its last commit to agent/x as the relay does, and gives the
// gate's answer. The remote has agent/x when the history moves remoteRef. The trusted base is main. The branch holds
// every path but boards/power/.
func checkHistory(t *testing.T, history []commit, maxCommits int) (*gate.Refusal, map[int]string) {
	t.Helper()
	return checkHistoryOf(t, benchProject, history, maxCommits)
}

// checkHistoryOf is checkHistory for a project as the gateway names it.
func checkHistoryOf(t *testing.T, project relayapi.Project, history []commit, maxCommits int) (*gate.Refusal, map[int]string) {
	t.Helper()
	g := gitx.Git{}
	dir, ids := importHistory(t, g, history)
	r := &Relay{git: g, cfg: Config{MaxCommits: maxCommits}}
	old, err := g.RevParse(t.Context(), dir, remoteRef)
	if err != nil {
		t.Fatal(err)
	}
	u, _, err := r.update(t.Context(), dir, project, "main", "agent/x", old, ids[len(history)])
	if err != nil {
		t.Fatal(err)
	}
	pol := gate.Policy{Protected: []string{"main"}, AllowedBranch: "agent/x", AllPaths: true, DeniedPaths: []string{"boards/power/"}}
	return gate.Check(pol, u), ids
}

const (
	mainRef    = upstreamRefs + "main"
	remoteRef  = upstreamRefs + "agent/x"
	sessionRef = sessionRefs + "agent/x"
)

// A commit in the middle of a branch that changes a denied path, or adds a link out of the tree, is refused, though a
// later commit takes the change back and the branch's change is clean. The refusal names the commit.
func TestACommitThatALaterCommitUndoesIsRefused(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		do, undo string
		want     string
	}{
		"denied path": {file("boards/power/p", "x"), del("boards/power/p"), `"boards/power/p" is in a unit that this branch does not hold`},
		"link out":    {link("out", "/etc/passwd"), del("out"), `"out" links to "/etc/passwd", outside the tree`},
	} {
		refusal, ids := checkHistory(t, []commit{
			{ref: mainRef, ops: []string{file("README", "r"), file("boards/power/q", "q")}},
			{ref: sessionRef, parents: []int{1}, ops: []string{file("src/a", "1")}},
			{ref: sessionRef, parents: []int{2}, ops: []string{tt.do}},
			{ref: sessionRef, parents: []int{3}, ops: []string{tt.undo}},
		}, 0)
		if refusal == nil || refusal.Detail != "commit "+ids[3]+": "+tt.want {
			t.Errorf("%s: refusal = %v", name, refusal)
		}
	}
}

func TestABranchOfAllowedCommitsPasses(t *testing.T) {
	t.Parallel()
	refusal, _ := checkHistory(t, []commit{
		{ref: mainRef, ops: []string{file("README", "r"), file("boards/power/q", "q")}},
		{ref: sessionRef, parents: []int{1}, ops: []string{file("src/a", "1"), link("src/l", "a")}},
		{ref: sessionRef, parents: []int{2}, ops: []string{file("src/a", "2"), del("src/l")}},
		{ref: sessionRef, parents: []int{3}, ops: []string{file("src/b", "1")}},
	}, 0)
	if refusal != nil {
		t.Errorf("refusal = %v", refusal)
	}
}

// A merge's change is the paths that differ from every parent. A merge of the base branch passes, though the base
// changed a denied path: that content is the remote's. A merge that changes a denied path itself is refused, though a
// later commit takes it back. So is a new side branch with a commit that changes one, though the merge takes the
// path back.
func TestMergeCommits(t *testing.T) {
	t.Parallel()
	base := []commit{
		{ref: mainRef, ops: []string{file("README", "r"), file("boards/power/q", "q")}},
		{ref: sessionRef, parents: []int{1}, ops: []string{file("src/a", "1")}},
		{ref: mainRef, parents: []int{1}, ops: []string{file("boards/power/q", "new")}},
	}
	for name, tt := range map[string]struct {
		more []commit
		// bad is the mark of the refused commit, or 0 when the push passes.
		bad int
	}{
		"of the base": {more: []commit{{ref: sessionRef, parents: []int{2, 3}, ops: []string{file("boards/power/q", "new")}}}},
		"that changes a denied": {more: []commit{
			{ref: sessionRef, parents: []int{2, 3}, ops: []string{file("boards/power/q", "mine")}},
			{ref: sessionRef, parents: []int{4}, ops: []string{file("boards/power/q", "new")}},
		}, bad: 4},
		"of a denied side branch": {more: []commit{
			{ref: sessionRefs + "side", parents: []int{2}, ops: []string{file("boards/power/q", "side")}},
			{ref: sessionRef, parents: []int{2, 4}, ops: []string{file("boards/power/q", "q")}},
		}, bad: 4},
	} {
		refusal, ids := checkHistory(t, append(slices.Clone(base), tt.more...), 0)
		switch {
		case tt.bad == 0 && refusal != nil:
			t.Errorf("%s: refusal = %v", name, refusal)
		case tt.bad != 0 && (refusal == nil || !strings.HasPrefix(refusal.Detail, "commit "+ids[tt.bad]+": ")):
			t.Errorf("%s: refusal = %v, want one of commit %d", name, refusal, tt.bad)
		}
	}
}

// A push with more new commits than the limit is refused. The relay reads one commit more than the limit, not all,
// oldest first.
func TestThePushOfTooManyCommitsIsRefused(t *testing.T) {
	t.Parallel()
	history := []commit{{ref: mainRef, ops: []string{file("README", "r")}}}
	for i := range 5 {
		history = append(history, commit{ref: sessionRef, parents: []int{i + 1}, ops: []string{file("src/a", strconv.Itoa(i))}})
	}
	if refusal, _ := checkHistory(t, history, 5); refusal != nil {
		t.Errorf("5 commits with a limit of 5: refusal = %v", refusal)
	}
	if refusal, _ := checkHistory(t, history, 4); refusal == nil || refusal.String() != "push refused (too-many-commits): the push brings more than 4 new commits" {
		t.Errorf("5 commits with a limit of 4: refusal = %v", refusal)
	}
	g := gitx.Git{}
	dir, ids := importHistory(t, g, history)
	r := &Relay{git: g, cfg: Config{MaxCommits: 2}}
	u, _, err := r.update(context.Background(), dir, benchProject, "main", "agent/x", "", ids[len(history)])
	if err != nil || len(u.Commits) != 3 || u.Commits[0].ID != ids[4] {
		t.Errorf("update read %+v (%v), want 3 commits from %s", u.Commits, err, ids[4])
	}
}

const (
	ci    = ".github/workflows/ci.yml"
	board = "boards/power/q"
)

// A branch that the remote has may merge the base branch, also when the base changed the repository's own machinery or
// a path that the branch may not change. But the merge must take the base's content, as the pull request would else
// take the base's change back. What the owner committed to the branch on the remote may stay, until the base changes
// the same path.
func TestAMergeOfTheBaseIntoABranchOnTheRemote(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		// remote is what the remote's branch changes, and base what the base changes since.
		remote, base string
		// merge is what the merge holds at the paths, on top of the branch.
		merge []string
		want  gate.Reason
	}{
		"the base's machinery":             {file("a", "1"), file(ci, "new"), []string{file(ci, "new")}, ""},
		"the base's new machinery":         {file("a", "1"), file(".gitmodules", "new"), []string{file(".gitmodules", "new")}, ""},
		"the base's deletion":              {file("a", "1"), del(ci), []string{del(ci)}, ""},
		"the base's denied path":           {file("a", "1"), file(board, "new"), []string{file(board, "new")}, ""},
		"the base's link out":              {file("a", "1"), link("out", "/etc"), []string{link("out", "/etc")}, ""},
		"the old machinery":                {file("a", "1"), file(ci, "new"), nil, gate.InfraPath},
		"machinery that the base deleted":  {file("a", "1"), del(ci), nil, gate.InfraPath},
		"the old denied path":              {file("a", "1"), file(board, "new"), nil, gate.PathNotAllowed},
		"machinery of its own":             {file("a", "1"), file(ci, "new"), []string{file(ci, "mine")}, gate.InfraPath},
		"the owner's machinery":            {file(ci, "owner"), file("b", "1"), []string{file("b", "1")}, ""},
		"the owner's, which the base took": {file(ci, "owner"), file(ci, "owner"), nil, ""},
		"the owner's over the base's":      {file(ci, "owner"), file(ci, "new"), nil, gate.InfraPath},
		"the base's over the owner's":      {file(ci, "owner"), file(ci, "new"), []string{file(ci, "new")}, ""},
		"without the owner's":              {file(ci, "owner"), file("b", "1"), []string{file("b", "1"), file(ci, "old")}, gate.InfraPath},
	} {
		refusal, _ := checkHistory(t, []commit{
			{ref: mainRef, ops: []string{file(ci, "old"), file(board, "old")}},
			{ref: remoteRef, parents: []int{1}, ops: []string{tt.remote}},
			{ref: mainRef, parents: []int{1}, ops: []string{tt.base}},
			{ref: sessionRef, parents: []int{2, 3}, ops: tt.merge},
		}, 0)
		if got := reason(refusal); got != tt.want {
			t.Errorf("%s: refusal = %v, want %q", name, refusal, tt.want)
		}
	}
}

// reason is the reason of a refusal, or "" when the push passes.
func reason(r *gate.Refusal) gate.Reason {
	if r == nil {
		return ""
	}
	return r.Reason
}

// A branch can have two fork points, after it merged two sides of the base's own history. Machinery that differs
// between them has no one right content, so it is refused, whichever side the merge takes.
func TestMachineryWithTwoForkPointsIsRefused(t *testing.T) {
	t.Parallel()
	for _, content := range []string{"old", "new"} {
		refusal, _ := checkHistory(t, []commit{
			{ref: mainRef, ops: []string{file(ci, "old")}},
			{ref: mainRef, parents: []int{1}, ops: []string{file("a", "1")}},
			{ref: sessionRefs + "side", parents: []int{1}, ops: []string{file(ci, "new")}},
			{ref: mainRef, parents: []int{2, 3}, ops: []string{file(ci, "new")}},
			{ref: sessionRef, parents: []int{2, 3}, ops: []string{file(ci, content)}},
		}, 0)
		if reason(refusal) != gate.InfraPath {
			t.Errorf("%s: refusal = %v", content, refusal)
		}
	}
}

// The gateway names the project's base branch. One that names another branch of the remote does not get that branch's
// workflow through: the relay compares with the base that it trusts.
func TestTheGatewaysBaseBranchDoesNotLetAWorkflowThrough(t *testing.T) {
	t.Parallel()
	lying := relayapi.Project{Name: "app", BaseBranch: "draft"}
	for name, remote := range map[string][]commit{
		"new branch":           {},
		"branch on the remote": {{ref: remoteRef, parents: []int{1}, ops: []string{file("a", "1")}}},
	} {
		history := append([]commit{
			{ref: mainRef, ops: []string{file(ci, "old")}},
			{ref: upstreamRefs + "draft", parents: []int{1}, ops: []string{file(ci, "draft")}},
		}, remote...)
		// The tip of the session's branch is the last commit before the merge, or main.
		tip := map[int]int{2: 1, 3: 3}[len(history)]
		history = append(history, commit{ref: sessionRef, parents: []int{tip, 2}, ops: []string{file(ci, "draft")}})

		refusal, _ := checkHistoryOf(t, lying, history, 0)

		if reason(refusal) != gate.InfraPath {
			t.Errorf("%s: refusal = %v", name, refusal)
		}
	}
}

func TestDefaultBranch(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]string{
		"ref: refs/heads/main\tHEAD\n111\tHEAD\n":             "main",
		"ref: refs/heads/x\trefs/remotes/o/HEAD\n111\tHEAD\n": "",
		"111\tHEAD\n":                     "",
		"":                                "",
		"ref: refs/heads/agent/x\tHEAD\n": "",
		"ref: refs/heads/--upload-pack=x\tHEAD\n111\tHEAD\n": "",
		"ref: refs/tags/v1\tHEAD\n111\tHEAD\n":               "",
	} {
		if got := defaultBranch(out); got != want {
			t.Errorf("defaultBranch(%q) = %q, want %q", out, got, want)
		}
	}
}
