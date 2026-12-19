package relay

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
)

// Refs in the quarantine repository: the remote's branches, and the session branches as the gateway has them.
const (
	upstreamRefs = "refs/upstream/"
	sessionRefs  = "refs/sessions/"
)

// repo makes the project's quarantine repository when needed.
func (r *Relay) repo(ctx context.Context, p gateway.RelayProject) (string, error) {
	dir := filepath.Join(r.cfg.StateDir, p.Name+".git")
	return dir, gitx.EnsureBare(ctx, r.git, dir)
}

// remoteTimeout is the longest time of one git command against a remote, so a remote that does not answer cannot
// stop the relay for every project.
const remoteTimeout = time.Hour

// remote runs git against the project's remote, with the project's ssh command: the options, then the remote, then
// the refspecs. It refuses a repo that would make git read the relay's own state.
func (r *Relay) remote(ctx context.Context, dir string, p gateway.RelayProject, opts []string, specs ...string) error {
	if err := gitx.CheckRepo(p.Repo, r.cfg.StateDir); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.remoteWait, remoteTimeout))
	defer cancel()
	args := []string{"-c", "protocol.ssh.allow=always", "-c", "protocol.https.allow=always"}
	if ssh := r.sshCommand(p.Name); ssh != "" {
		args = append(args, "-c", "core.sshCommand="+ssh)
	}
	args = append(append(args, opts...), "--end-of-options", p.Repo)
	_, err := r.git.Run(ctx, dir, append(args, specs...)...)
	return err
}

// gatewayGit runs git against the gateway's git endpoint of the project. The secret goes in the environment, not on
// the command line, so other users of the host cannot read it. The second header names the project's remote as the
// relay knows it: the gateway refuses a push to the cache when the owner changed the remote since.
func (r *Relay) gatewayGit(ctx context.Context, dir string, p gateway.RelayProject, args ...string) (string, error) {
	env := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + r.secret,
		"GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=" + gateway.HeaderRemote + ": " + gateway.RemoteID(p.Repo),
	}
	all := append([]string{"-c", "protocol.http.allow=always", "-c", "protocol.https.allow=always"}, args...)
	return r.git.RunEnv(ctx, dir, env, all...)
}

func (r *Relay) cacheURL(p gateway.RelayProject) string {
	return r.cfg.Gateway + "/v1/git/" + url.PathEscape(p.Name) + "/cache.git"
}

// sync fetches the remote's branches, then pushes the base branch and the protected branches into the gateway's
// cache. It gives the base branch's commit, or "" when the remote has none.
func (r *Relay) sync(ctx context.Context, p gateway.RelayProject) (string, error) {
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

func (r *Relay) fetchRemote(ctx context.Context, dir string, p gateway.RelayProject) error {
	return r.remote(ctx, dir, p, []string{"fetch", "--quiet", "--no-tags", "--prune"}, "+refs/heads/*:"+upstreamRefs+"*")
}

// sessionBranches lists the session branches in the gateway's cache.
func (r *Relay) sessionBranches(ctx context.Context, p gateway.RelayProject) ([]string, error) {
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
// no error, so the gateway gets its report again. A branch name that no session may push is refused before git
// runs, with no commit.
func (r *Relay) push(ctx context.Context, p gateway.RelayProject, branch string) (string, string, error) {
	if !gate.ValidBranch(branch) || !strings.HasPrefix(branch, gate.AgentPrefix) {
		return "", fmt.Sprintf("push refused (%s): %q is not a branch that a session may push", gate.WrongBranch, branch), nil
	}
	dir, err := r.repo(ctx, p)
	if err != nil {
		return "", "", err
	}
	// Every object that the fetch brings is checked: transfer.fsckObjects is on for every git command.
	if _, err := r.gatewayGit(ctx, dir, p, "fetch", "--quiet", "--no-tags", "--end-of-options", r.cacheURL(p),
		"+refs/heads/"+branch+":"+sessionRefs+branch); err != nil {
		return "", "", err
	}
	commit, err := r.git.RevParse(ctx, dir, sessionRefs+branch)
	if err != nil {
		return "", "", err
	}
	if err := r.fetchRemote(ctx, dir, p); err != nil {
		return commit, "", err
	}
	u, ids, err := r.update(ctx, dir, p, branch, commit)
	if err != nil {
		return commit, "", err
	}
	if u.Old == commit {
		return commit, "", nil
	}
	var pol gate.Policy
	if err := r.getJSON(ctx, "/v1/policy?project="+url.QueryEscape(p.Name)+"&branch="+url.QueryEscape(branch), &pol); err != nil {
		if se, ok := errors.AsType[*StatusError](err); ok && se.Status == http.StatusForbidden {
			return commit, se.Body, nil
		}
		return commit, "", err
	}
	if refusal := gate.Check(pol, u); refusal != nil {
		return commit, refusal.String(), nil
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
	_, err = r.git.Run(ctx, dir, "update-ref", upstreamRefs+branch, commit)
	return commit, "", err
}

// update describes the push of commit to branch for the gate: the remote's tip, whether it is a fast-forward, the
// change of the branch, the change of each new commit, and the new blobs. It also gives the object id of each blob.
func (r *Relay) update(ctx context.Context, dir string, p gateway.RelayProject, branch, commit string) (gate.Update, []string, error) {
	u := gate.Update{
		Ref: "refs/heads/" + branch, New: commit, Old: strings.Repeat("0", len(commit)),
		MaxCommits: cmp.Or(r.cfg.MaxCommits, gate.DefaultMaxCommits),
	}
	old, err := r.git.RevParse(ctx, dir, upstreamRefs+branch)
	if err != nil {
		return u, nil, err
	}
	from := old
	if old != "" {
		u.Old = old
		if old == commit {
			return u, nil, nil
		}
		_, err := r.git.Run(ctx, dir, "merge-base", "--is-ancestor", old, commit)
		u.FastForward = err == nil
		if err != nil && !gitx.IsExit(err, 1) {
			return u, nil, err
		}
	} else if from, err = r.forkPoint(ctx, dir, p, commit); err != nil {
		return u, nil, err
	}
	if u.Change, u.Commits, err = r.changes(ctx, dir, from, commit, u.MaxCommits); err != nil {
		return u, nil, err
	}
	var ids []string
	u.Blobs, ids, err = r.blobs(ctx, dir, commit)
	return u, ids, err
}

// forkPoint is where a new branch left the base branch, or the empty tree when they share nothing.
func (r *Relay) forkPoint(ctx context.Context, dir string, p gateway.RelayProject, commit string) (string, error) {
	base, err := r.git.RevParse(ctx, dir, upstreamRefs+p.BaseBranch)
	if err != nil {
		return "", err
	}
	if base != "" {
		out, err := r.git.Run(ctx, dir, "merge-base", commit, base)
		if err == nil {
			return strings.TrimSpace(out), nil
		}
		if !gitx.IsExit(err, 1) {
			return "", err
		}
	}
	return r.emptyTree(ctx, dir)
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

// changes gives the branch's change, between the commits from and to, and the change of each commit that to brings
// and the remote does not have, oldest first. It reads at most limit+1 commits, in one git process. A merge's change
// is git's combined diff: only the paths whose content differs from every parent.
func (r *Relay) changes(ctx context.Context, dir, from, to string, limit int) (gate.Change, []gate.Commit, error) {
	out, err := r.git.Run(ctx, dir, "diff", "--raw", "-z", "--no-renames", "--no-abbrev", "--end-of-options", from, to)
	if err != nil {
		return gate.Change{}, nil, err
	}
	branch, _, err := parseRaw(out)
	if err != nil {
		return branch, nil, err
	}
	// to is an object id from rev-parse, so it cannot be an option.
	out, err = r.git.Run(ctx, dir, "log", "--raw", "-z", "--no-renames", "--no-abbrev", "-c", "--root", "--reverse",
		"--format=commit %H", "--max-count="+strconv.Itoa(limit+1), to, "--not", "--glob="+upstreamRefs+"*")
	if err != nil {
		return branch, nil, err
	}
	_, commits, err := parseRaw(out)
	if err != nil {
		return branch, nil, err
	}
	all := []*gate.Change{&branch}
	for i := range commits {
		all = append(all, &commits[i].Change)
	}
	return branch, commits, r.links(ctx, dir, all)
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
	targets, err := r.contents(ctx, dir, small, sizes)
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

// contents reads the content of each object of the given sizes, in one git process. Each object of git's output is
// "<id> <type> <size>", a new line, the content, and a new line.
func (r *Relay) contents(ctx context.Context, dir string, ids []string, sizes map[string]int64) (map[string]string, error) {
	if len(ids) == 0 {
		return map[string]string{}, nil
	}
	out, err := r.git.RunInput(ctx, dir, nil, strings.NewReader(strings.Join(ids, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	return splitBatch(out, ids, sizes)
}

// splitBatch splits the output of cat-file --batch into the content of each object. Only link targets come here,
// so each one is at most gate.MaxSymlinkTarget bytes.
func splitBatch(out string, ids []string, sizes map[string]int64) (map[string]string, error) {
	contents := make(map[string]string, len(ids))
	for _, id := range ids {
		header, rest, _ := strings.Cut(out, "\n")
		n := sizes[id]
		if !strings.HasPrefix(header, id+" ") || n < 0 || n > gate.MaxSymlinkTarget || n >= int64(len(rest)) {
			return nil, fmt.Errorf("cat-file --batch: unexpected %q", header)
		}
		size := int(n)
		contents[id], out = rest[:size], rest[size+1:]
	}
	return contents, nil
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

// blobHashes reads the sha256 of each blob's content, when the policy lists sample hashes. Blobs over the size limit
// are refused before, so only small blobs are read.
func (r *Relay) blobHashes(ctx context.Context, dir string, pol gate.Policy, blobs []gate.Blob, ids []string) error {
	if len(pol.SampleHashes) == 0 {
		return nil
	}
	for i, id := range ids {
		h := sha256.New()
		if err := r.git.Stream(ctx, dir, h, "cat-file", "blob", id); err != nil {
			return err
		}
		blobs[i].SHA256 = hex.EncodeToString(h.Sum(nil))
	}
	return nil
}
