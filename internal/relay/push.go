package relay

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// Refs in the quarantine repository: the remote's branches, the session branches as the gateway has them, and the
// last commit of each session branch that the remote had.
const (
	upstreamRefs = "refs/upstream/"
	sessionRefs  = "refs/sessions/"
	pushedRefs   = "refs/pushed/"
)

// pushedRef is the ref of the last commit of a session branch that the remote had. It names the remote too: a project
// with a new repo has pushed nothing there yet.
func pushedRef(p relayapi.Project, branch string) string {
	return pushedRefs + relayapi.RemoteID(p.Repo) + "/" + branch
}

// repo makes the project's quarantine repository when needed.
func (r *Relay) repo(ctx context.Context, p relayapi.Project) (string, error) {
	dir := filepath.Join(r.cfg.StateDir, p.Name+".git")
	return dir, gitx.EnsureBare(ctx, r.git, dir)
}

// remoteTimeout is the longest time of one git command against a remote, so a remote that does not answer cannot
// stop the relay for every project.
const remoteTimeout = time.Hour

// remote runs git against the project's remote, with the project's ssh command: the options, then the remote, then
// the refspecs. It refuses a repo that would make git read the relay's own state.
func (r *Relay) remote(ctx context.Context, dir string, p relayapi.Project, opts []string, specs ...string) error {
	_, err := r.remoteOut(ctx, dir, p, opts, specs...)
	return err
}

// remoteOut is remote, and gives git's output.
func (r *Relay) remoteOut(ctx context.Context, dir string, p relayapi.Project, opts []string, specs ...string) (string, error) {
	if err := gitx.CheckRepo(p.Repo, r.cfg.StateDir); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.remoteWait, remoteTimeout))
	defer cancel()
	args := []string{"-c", "protocol.ssh.allow=always", "-c", "protocol.https.allow=always"}
	if ssh := r.sshCommand(p); ssh != "" {
		args = append(args, "-c", "core.sshCommand="+ssh)
	}
	args = append(append(args, opts...), "--end-of-options", p.Repo)
	return r.git.Run(ctx, dir, append(args, specs...)...)
}

// gatewayGit runs git against the gateway's git endpoint of the project. The secret goes in the environment, not on
// the command line, so other users of the host cannot read it. The second header names the project's remote as the
// relay knows it: the gateway refuses a push to the cache when the owner changed the remote since.
func (r *Relay) gatewayGit(ctx context.Context, dir string, p relayapi.Project, args ...string) (string, error) {
	env := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + r.secret,
		"GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=" + relayapi.HeaderRemote + ": " + relayapi.RemoteID(p.Repo),
	}
	all := append([]string{"-c", "protocol.http.allow=always", "-c", "protocol.https.allow=always"}, args...)
	return r.git.RunEnv(ctx, dir, env, all...)
}

func (r *Relay) cacheURL(p relayapi.Project) string {
	return r.cfg.Gateway + "/v1/git/" + url.PathEscape(p.Name) + "/cache.git"
}

// sync fetches the remote's branches, then pushes the base branch and the protected branches into the gateway's
// cache. It gives the base branch's commit, or "" when the remote has none.
func (r *Relay) sync(ctx context.Context, p relayapi.Project) (string, error) {
	dir, err := r.repo(ctx, p)
	if err != nil {
		return "", err
	}
	if err := r.fetchRemote(ctx, dir, p); err != nil {
		return "", err
	}
	var specs []string
	// The protected branches hold the base branch.
	for _, b := range p.Protected {
		id, err := r.git.RevParse(ctx, dir, upstreamRefs+b)
		if err != nil {
			return "", err
		}
		if id != "" && !strings.HasPrefix(b, gate.AgentPrefix) {
			specs = append(specs, upstreamRefs+b+":refs/heads/"+b)
		}
	}
	if len(specs) > 0 {
		args := append([]string{"push", "--quiet", "--no-verify", "--end-of-options", r.cacheURL(p)}, specs...)
		if _, err := r.gatewayGit(ctx, dir, p, args...); err != nil {
			return "", err
		}
	}
	return r.git.RevParse(ctx, dir, upstreamRefs+p.BaseBranch)
}

func (r *Relay) fetchRemote(ctx context.Context, dir string, p relayapi.Project) error {
	return r.remote(ctx, dir, p, []string{"fetch", "--quiet", "--no-tags", "--prune"}, "+refs/heads/*:"+upstreamRefs+"*")
}

// sessionBranches lists the session branches in the gateway's cache.
func (r *Relay) sessionBranches(ctx context.Context, p relayapi.Project) ([]string, error) {
	dir, err := r.repo(ctx, p)
	if err != nil {
		return nil, err
	}
	out, err := r.gatewayGit(ctx, dir, p, "ls-remote", "--heads", "--end-of-options", r.cacheURL(p), "refs/heads/"+gate.AgentPrefix+"*")
	if err != nil {
		return nil, err
	}
	var branches []string
	for line := range strings.Lines(out) {
		_, ref, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			branches = append(branches, b)
		}
	}
	return branches, nil
}

// push takes one session branch from the gateway to the remote (docs/design.md, section 8.4, steps 2 to 4). It gives
// the commit, and a refusal or an error. A branch that the remote already has at that commit gives no refusal and
// no error, so the gateway gets its report again. So does a branch that the remote had at that commit and deleted
// since: it is not pushed again until it has a new commit. A branch name that no session may push is refused before git
// runs, with no commit.
func (r *Relay) push(ctx context.Context, p relayapi.Project, branch string) (string, string, error) {
	if !gate.ValidBranch(branch) || !strings.HasPrefix(branch, gate.AgentPrefix) {
		return "", fmt.Sprintf("push refused (%s): %q is not a branch that a session may push", gate.WrongBranch, branch), nil
	}
	dir, err := r.repo(ctx, p)
	if err != nil {
		return "", "", err
	}
	commit, err := r.fetchSession(ctx, dir, p, branch)
	if err != nil {
		return "", "", err
	}
	if err := r.fetchRemote(ctx, dir, p); err != nil {
		return commit, "", err
	}
	old, done, err := r.remoteTip(ctx, dir, p, branch, commit)
	if done || err != nil {
		return commit, "", err
	}
	base, err := r.trustedBase(ctx, dir, p)
	if err != nil {
		return commit, "", err
	}
	u, ids, err := r.update(ctx, dir, p, base, branch, old, commit)
	if err != nil {
		return commit, "", err
	}
	var pol gate.Policy
	if err := r.getJSON(ctx, "/v1/policy?project="+url.QueryEscape(p.Name)+"&branch="+url.QueryEscape(branch), &pol); err != nil {
		if se, ok := errors.AsType[*StatusError](err); ok && se.Status == http.StatusForbidden {
			return commit, se.Body, nil
		}
		return commit, "", err
	}
	if refusal := gate.Check(pol, u); refusal != nil {
		return commit, refusal.String() + baseHint(refusal, p, base), nil
	}
	if err := r.blobHashes(ctx, dir, pol, u.Blobs, ids); err != nil {
		return commit, "", err
	}
	if refusal := gate.Check(pol, u); refusal != nil {
		return commit, refusal.String(), nil
	}
	if err := r.remote(ctx, dir, p, []string{"push", "--quiet", "--no-verify"}, commit+":refs/heads/"+branch); err != nil {
		return commit, "", err
	}
	for _, ref := range []string{upstreamRefs + branch, pushedRef(p, branch)} {
		if _, err := r.git.Run(ctx, dir, "update-ref", ref, commit); err != nil {
			return commit, "", err
		}
	}
	return commit, "", nil
}

// fetchSession fetches a session branch from the gateway's cache and gives its commit. Every object that the fetch
// brings is checked: transfer.fsckObjects is on for every git command.
func (r *Relay) fetchSession(ctx context.Context, dir string, p relayapi.Project, branch string) (string, error) {
	if _, err := r.gatewayGit(ctx, dir, p, "fetch", "--quiet", "--no-tags", "--end-of-options", r.cacheURL(p),
		"+refs/heads/"+branch+":"+sessionRefs+branch); err != nil {
		return "", err
	}
	return r.git.RevParse(ctx, dir, sessionRefs+branch)
}

// remoteTip gives the remote's commit of a session branch, or "" when the remote does not have the branch. done is
// true when there is nothing to push: the remote has the branch at commit, or had it and deleted it since.
func (r *Relay) remoteTip(ctx context.Context, dir string, p relayapi.Project, branch, commit string) (tip string, done bool, err error) {
	tip, err = r.git.RevParse(ctx, dir, upstreamRefs+branch)
	switch {
	case err != nil:
		return "", false, err
	case tip == commit:
		_, err = r.git.Run(ctx, dir, "update-ref", pushedRef(p, branch), commit)
		return tip, true, err
	case tip == "":
		done, err = r.hadCommit(ctx, dir, p, branch, commit)
	}
	return tip, done, err
}

// hadCommit reports whether the remote had the branch at this commit or a later one before.
func (r *Relay) hadCommit(ctx context.Context, dir string, p relayapi.Project, branch, commit string) (bool, error) {
	last, err := r.git.RevParse(ctx, dir, pushedRef(p, branch))
	if err != nil || last == "" {
		return false, err
	}
	return r.git.IsAncestor(ctx, dir, commit, last)
}

// trustedBase names the base branch for the check of the repository's own machinery: the one of the config, else the
// remote's default branch. It is "" when the remote names none that the relay can trust. The gateway has no say in it.
func (r *Relay) trustedBase(ctx context.Context, dir string, p relayapi.Project) (string, error) {
	if b, ok := r.cfg.BaseBranches[p.Name]; ok {
		return b, nil
	}
	out, err := r.remoteOut(ctx, dir, p, []string{"ls-remote", "--symref"}, "HEAD")
	if err != nil {
		return "", err
	}
	return defaultBranch(out), nil
}

// defaultBranch reads the branch of HEAD from the output of git ls-remote --symref.
func defaultBranch(out string) string {
	for line := range strings.Lines(out) {
		ref, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if b, ok := strings.CutPrefix(ref, "ref: refs/heads/"); ok && name == "HEAD" && canBeBase(b) {
			return b
		}
	}
	return ""
}

// canBeBase reports whether a branch can be a trusted base: a valid name that no session may push.
func canBeBase(branch string) bool {
	return gate.ValidBranch(branch) && !strings.HasPrefix(branch, gate.AgentPrefix)
}

// baseHint says which branch the relay compared the repository's own machinery with, when that is not the project's
// base branch.
func baseHint(refusal *gate.Refusal, p relayapi.Project, base string) string {
	if refusal.Reason != gate.InfraPath || base == p.BaseBranch {
		return ""
	}
	return fmt.Sprintf(" (the relay compares it with branch %q, not with the project's base branch %q: see baseBranches in the relay's config)", base, p.BaseBranch)
}

// update describes the push of commit to branch for the gate: the remote's tip old, or "" for a new branch, whether
// it is a fast-forward, the change of the branch, the change of each new commit, and the new blobs. It also gives the
// object id of each blob. The repository's own machinery is compared with the branch trusted, every other path with
// the project's base branch.
func (r *Relay) update(ctx context.Context, dir string, p relayapi.Project, trusted, branch, old, commit string) (gate.Update, []string, error) {
	u := gate.Update{
		Ref: "refs/heads/" + branch, New: commit, Old: cmp.Or(old, strings.Repeat("0", len(commit))),
		MaxCommits: cmp.Or(r.cfg.MaxCommits, gate.DefaultMaxCommits),
	}
	var err error
	if old != "" {
		if u.FastForward, err = r.git.IsAncestor(ctx, dir, old, commit); err != nil {
			return u, nil, err
		}
	}
	own, err := r.ownChange(ctx, dir, p.BaseBranch, old, commit)
	if err != nil {
		return u, nil, err
	}
	infra := own
	if trusted != p.BaseBranch {
		if infra, err = r.ownChange(ctx, dir, trusted, old, commit); err != nil {
			return u, nil, err
		}
	}
	addChange(&u.Change, own, func(path string) bool { return !gate.IsInfra(path) })
	addChange(&u.Change, infra, gate.IsInfra)
	if u.Commits, err = r.commits(ctx, dir, commit, u.MaxCommits); err != nil {
		return u, nil, err
	}
	all := []*gate.Change{&u.Change}
	for i := range u.Commits {
		all = append(all, &u.Commits[i].Change)
	}
	if err := r.links(ctx, dir, all); err != nil {
		return u, nil, err
	}
	var ids []string
	u.Blobs, ids, err = r.blobs(ctx, dir, commit)
	return u, ids, err
}

// ownChange gives the paths that a branch changes itself, between the remote's tip old and commit. A merge of the
// base branch also changes paths, but that content is the base's. So each path is compared on both sides, as the
// branch has it and as the base had it where the branch left it:
//
//   - A path that the branch changes since old is the base's own change when it is now as in the base, and the base
//     changed it since old. Any other one is the branch's.
//   - A path that the branch leaves as it was in old is the branch's change when the base changed it since old, and
//     the branch is not as the base: a merge left the base's change out.
//
// A new branch has no old. Its own change is every path that is not as in the base.
func (r *Relay) ownChange(ctx context.Context, dir, baseBranch, old, commit string) (gate.Change, error) {
	from, err := r.forkPoints(ctx, dir, baseBranch, commit)
	if err != nil {
		return gate.Change{}, err
	}
	notAsBase, err := r.diff(ctx, dir, from, []string{commit})
	if err != nil || old == "" {
		return notAsBase, err
	}
	sinceOld, err := r.diff(ctx, dir, []string{old}, []string{commit})
	if err != nil {
		return gate.Change{}, err
	}
	oldFrom, err := r.forkPoints(ctx, dir, baseBranch, old)
	if err != nil {
		return gate.Change{}, err
	}
	var baseMoved gate.Change
	if !slices.Equal(oldFrom, from) {
		if baseMoved, err = r.diff(ctx, dir, oldFrom, from); err != nil {
			return gate.Change{}, err
		}
	}
	var own gate.Change
	addChange(&own, sinceOld, func(path string) bool { return has(notAsBase, path) || !has(baseMoved, path) })
	addChange(&own, notAsBase, func(path string) bool { return !has(sinceOld, path) && has(baseMoved, path) })
	return own, nil
}

func has(c gate.Change, path string) bool {
	_, ok := c.IDs[path]
	return ok
}

// addChange adds the paths of from that keep accepts to c, without the ones that c has.
func addChange(c *gate.Change, from gate.Change, keep func(path string) bool) {
	added := map[string]bool{}
	for _, path := range from.Paths {
		if has(*c, path) || !keep(path) {
			continue
		}
		if c.IDs == nil {
			c.IDs = map[string]string{}
		}
		added[path], c.IDs[path] = true, from.IDs[path]
		c.Paths = append(c.Paths, path)
	}
	for _, l := range from.Symlinks {
		if added[l.Path] {
			c.Symlinks = append(c.Symlinks, l)
		}
	}
	for _, path := range from.Gitlinks {
		if added[path] {
			c.Gitlinks = append(c.Gitlinks, path)
		}
	}
}

// diff gives the paths that differ between any commit of from and any of to. Most often each is one commit: a branch
// has more than one fork point only after merges in both directions. Then a path counts when it differs from one.
func (r *Relay) diff(ctx context.Context, dir string, from, to []string) (gate.Change, error) {
	var all gate.Change
	for _, a := range from {
		for _, b := range to {
			out, err := r.git.Run(ctx, dir, "diff", "--raw", "-z", "--no-renames", "--no-abbrev", "--end-of-options", a, b)
			if err != nil {
				return all, err
			}
			c, _, err := parseRaw(out)
			if err != nil {
				return all, err
			}
			addChange(&all, c, func(string) bool { return true })
		}
	}
	return all, nil
}

// forkPoints gives where a commit left a branch of the remote, sorted, or the empty tree when they share nothing or
// the remote has no such branch.
func (r *Relay) forkPoints(ctx context.Context, dir, baseBranch, commit string) ([]string, error) {
	base, err := r.git.RevParse(ctx, dir, upstreamRefs+baseBranch)
	if err != nil {
		return nil, err
	}
	if base != "" {
		out, err := r.git.Run(ctx, dir, "merge-base", "--all", commit, base)
		if err == nil {
			return slices.Sorted(slices.Values(strings.Fields(out))), nil
		}
		if !gitx.IsExit(err, 1) {
			return nil, err
		}
	}
	empty, err := r.emptyTree(ctx, dir)
	return []string{empty}, err
}

// emptyTree writes the empty tree and gives its id.
func (r *Relay) emptyTree(ctx context.Context, dir string) (string, error) {
	out, err := r.git.RunInput(ctx, dir, nil, strings.NewReader(""), "mktree")
	return strings.TrimSpace(out), err
}

// symlinkMode and gitlinkMode are git's file modes of a symbolic link and of a submodule's commit.
const (
	symlinkMode = "120000"
	gitlinkMode = "160000"
)

// commits gives the change of each commit that to brings and the remote does not have, oldest first. It reads at most
// limit+1 commits, in one git process. A merge's change is git's combined diff: only the paths whose content differs
// from every parent. The links get their paths only.
func (r *Relay) commits(ctx context.Context, dir, to string, limit int) ([]gate.Commit, error) {
	// to is an object id from rev-parse, so it cannot be an option.
	out, err := r.git.Run(ctx, dir, "log", "--raw", "-z", "--no-renames", "--no-abbrev", "-c", "--root", "--reverse",
		"--format=commit %H", "--max-count="+strconv.Itoa(limit+1), to, "--not", "--glob="+upstreamRefs+"*")
	if err != nil {
		return nil, err
	}
	_, commits, err := parseRaw(out)
	return commits, err
}

// parseRaw reads the raw output of git diff or git log with -z. Each entry is ":<old mode> <new mode> <old id>
// <new id> <status>", NUL, the path, NUL. A merge's combined entry has one more colon, mode and id for each more
// parent. log starts each commit with "commit <id>", NUL. The entries before the first commit are the diff's change.
// The links get their paths only: links reads their targets.
func parseRaw(out string) (gate.Change, []gate.Commit, error) {
	var head gate.Change
	var commits []gate.Commit
	c := &head
	for fields := strings.Split(out, "\x00"); len(fields) > 0; fields = fields[1:] {
		field := strings.TrimLeft(fields[0], "\n")
		if id, ok := strings.CutPrefix(field, "commit "); ok {
			commits = append(commits, gate.Commit{ID: id})
			c = &commits[len(commits)-1].Change
			continue
		}
		if field == "" {
			continue
		}
		parents := len(field) - len(strings.TrimLeft(field, ":"))
		meta := strings.Fields(field[parents:])
		if parents == 0 || len(meta) != 2*parents+3 || len(fields) < 2 {
			return head, nil, fmt.Errorf("git raw output: unexpected %q", field)
		}
		path := fields[1]
		fields = fields[1:]
		c.Paths = append(c.Paths, path)
		if c.IDs == nil {
			c.IDs = map[string]string{}
		}
		c.IDs[path] = meta[2*parents+1]
		switch meta[parents] {
		case symlinkMode:
			c.Symlinks = append(c.Symlinks, gate.Symlink{Path: path})
		case gitlinkMode:
			c.Gitlinks = append(c.Gitlinks, path)
		}
	}
	return head, commits, nil
}

// links reads the size and the target of each link of the changes, with two git processes for all of them. A blob
// over gate.MaxSymlinkTarget is not read: the gate refuses it by size.
func (r *Relay) links(ctx context.Context, dir string, changes []*gate.Change) error {
	var ids []string
	for _, c := range changes {
		for _, l := range c.Symlinks {
			ids = append(ids, c.IDs[l.Path])
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	sizes, err := r.sizes(ctx, dir, ids)
	if err != nil {
		return err
	}
	small := slices.DeleteFunc(ids, func(id string) bool { return sizes[id] > gate.MaxSymlinkTarget })
	targets := make(map[string]string, len(small))
	err = r.contents(ctx, dir, small, func(i int, content io.Reader) error {
		target, err := guard.ReadAll(content, gate.MaxSymlinkTarget)
		targets[small[i]] = string(target)
		return err
	})
	if err != nil {
		return err
	}
	for _, c := range changes {
		for i, l := range c.Symlinks {
			id := c.IDs[l.Path]
			c.Symlinks[i].Size, c.Symlinks[i].Target = sizes[id], targets[id]
		}
	}
	return nil
}

// sizes reads the size of each object, in one git process.
func (r *Relay) sizes(ctx context.Context, dir string, ids []string) (map[string]int64, error) {
	out, err := r.git.RunInput(ctx, dir, nil, strings.NewReader(strings.Join(ids, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objectsize)")
	if err != nil {
		return nil, err
	}
	sizes := map[string]int64{}
	for line := range strings.Lines(out) {
		id, sizeText, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("cat-file %q: %w", line, err)
		}
		sizes[id] = size
	}
	if len(sizes) != len(ids) {
		return nil, fmt.Errorf("cat-file: %d sizes for %d objects", len(sizes), len(ids))
	}
	return sizes, nil
}

// contents gives read the content of each object, in the order of ids, from one git process. Each object of git's
// output is "<id> <type> <size>", a new line, the content, and a new line.
func (r *Relay) contents(ctx context.Context, dir string, ids []string, read func(i int, content io.Reader) error) error {
	if len(ids) == 0 {
		return nil
	}
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := r.git.Stream(ctx, dir, strings.NewReader(strings.Join(ids, "\n")+"\n"), in, "cat-file", "--batch")
		_ = in.CloseWithError(err)
		done <- err
	}()
	err := readBatch(bufio.NewReader(out), ids, read)
	_ = out.CloseWithError(err) // git stops when the reader has failed.
	return errors.Join(err, <-done)
}

// readBatch reads the output of cat-file --batch for ids.
func readBatch(out *bufio.Reader, ids []string, read func(i int, content io.Reader) error) error {
	for i, id := range ids {
		line, err := out.ReadSlice('\n') // It fails at a line that is longer than the reader's buffer.
		if err != nil {
			return fmt.Errorf("cat-file --batch: %w", err)
		}
		header := string(line)
		f := strings.Fields(header)
		if len(f) != 3 || f[0] != id {
			return fmt.Errorf("cat-file --batch: unexpected %q", header)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return fmt.Errorf("cat-file %q: %w", header, err)
		}
		content := &io.LimitedReader{R: out, N: size}
		if err := read(i, content); err != nil {
			return err
		}
		if end, err := out.ReadByte(); err != nil || end != '\n' || content.N != 0 {
			return fmt.Errorf("cat-file --batch: the content of %s does not have %d bytes", id, size)
		}
	}
	return nil
}

// blobs lists the blobs that commit brings and the remote does not have, with their sizes and object ids. The
// sha256 sums are not read yet.
func (r *Relay) blobs(ctx context.Context, dir, commit string) ([]gate.Blob, []string, error) {
	objects, err := r.git.Run(ctx, dir, "rev-list", "--objects", commit, "--not", "--glob="+upstreamRefs+"*")
	if err != nil || objects == "" {
		return nil, nil, err
	}
	// Each line of rev-list is an object id and its path, which %(rest) gives back.
	check, err := r.git.RunInput(ctx, dir, nil, strings.NewReader(objects), "cat-file", "--batch-check=%(objecttype) %(objectname) %(objectsize) %(rest)")
	if err != nil {
		return nil, nil, err
	}
	var blobs []gate.Blob
	var ids []string
	for line := range strings.Lines(check) {
		typ, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		id, rest, _ := strings.Cut(rest, " ")
		sizeText, path, _ := strings.Cut(rest, " ")
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("cat-file %q: %w", line, err)
		}
		if typ == "blob" {
			blobs = append(blobs, gate.Blob{Path: path, Size: size})
			ids = append(ids, id)
		}
	}
	return blobs, ids, nil
}

// blobHashes reads the sha256 of each blob's content, with one git process for all of them, when the policy lists sample hashes. Blobs over the size limit
// are refused before, so only small blobs are read.
func (r *Relay) blobHashes(ctx context.Context, dir string, pol gate.Policy, blobs []gate.Blob, ids []string) error {
	if len(pol.SampleHashes) == 0 {
		return nil
	}
	return r.contents(ctx, dir, ids, func(i int, content io.Reader) error {
		h := sha256.New()
		_, err := io.Copy(h, content)
		blobs[i].SHA256 = hex.EncodeToString(h.Sum(nil))
		return err
	})
}
