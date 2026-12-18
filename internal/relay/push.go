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
	"net/url"
	"os/exec"
	"path/filepath"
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
	if err := r.checkRepo(p.Repo); err != nil {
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

// checkRepo refuses an empty repo, and a repo on this host that is not a plain absolute path or that is in the relay's
// state folder, where a project could read another project's quarantine repository. As git tells them apart, a repo
// is on this host when it is a file:// address, or has no "://" and no "host:" before its first "/".
func (r *Relay) checkRepo(repo string) error {
	path, file := strings.CutPrefix(repo, "file://")
	colon, slash := strings.IndexByte(repo, ':'), strings.IndexByte(repo, '/')
	switch {
	case repo == "":
		return errors.New("the project has no repo")
	case !file && (strings.Contains(repo, "://") || colon > 0 && (slash < 0 || colon < slash)):
		return nil
	case !filepath.IsAbs(path) || strings.Contains(path, "%"):
		return fmt.Errorf("repo %q: a repo on this host must be a plain absolute path", repo)
	}
	if rel, _ := filepath.Rel(realPath(r.cfg.StateDir), realPath(path)); rel != ".." && !strings.HasPrefix(rel, "../") {
		return fmt.Errorf("repo %q is in the relay's state folder", repo)
	}
	return nil
}

// realPath is path with its symbolic links resolved, or path when it does not exist.
func realPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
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
		var se *StatusError
		if errors.As(err, &se) && se.Status == 403 {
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
// changed paths and the new blobs. It also gives the object id of each blob.
func (r *Relay) update(ctx context.Context, dir string, p gateway.RelayProject, branch, commit string) (gate.Update, []string, error) {
	u := gate.Update{Ref: "refs/heads/" + branch, New: commit, Old: strings.Repeat("0", len(commit))}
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
	if u.Paths, u.IDs, u.Symlinks, err = r.paths(ctx, dir, from, commit); err != nil {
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
	out, err := r.git.RunInput(ctx, dir, nil, strings.NewReader(""), "hash-object", "-t", "tree", "--stdin")
	return strings.TrimSpace(out), err
}

// symlinkMode is git's file mode of a symbolic link.
const symlinkMode = "120000"

// paths lists every path that changed between from and to with its object id at to, and the symbolic links among them
// with their targets.
func (r *Relay) paths(ctx context.Context, dir, from, to string) ([]string, map[string]string, []gate.Symlink, error) {
	out, err := r.git.Run(ctx, dir, "diff", "--raw", "-z", "--no-renames", "--no-abbrev", "--end-of-options", from, to)
	if err != nil {
		return nil, nil, nil, err
	}
	// Each entry is ":<old mode> <new mode> <old id> <new id> <status>", NUL, the path, NUL.
	fields := strings.FieldsFunc(out, func(c rune) bool { return c == 0 })
	var paths []string
	ids := map[string]string{}
	var links []gate.Symlink
	for len(fields) >= 2 {
		meta, path := strings.Fields(fields[0]), fields[1]
		fields = fields[2:]
		paths = append(paths, path)
		if len(meta) != 5 {
			continue
		}
		ids[path] = meta[3]
		if meta[1] != symlinkMode {
			continue
		}
		link, err := r.symlink(ctx, dir, path, meta[3])
		if err != nil {
			return nil, nil, nil, err
		}
		links = append(links, link)
	}
	return paths, ids, links, nil
}

// symlink reads the target of a link. A blob over gate.MaxSymlinkTarget is not read: the gate refuses it by size.
func (r *Relay) symlink(ctx context.Context, dir, path, id string) (gate.Symlink, error) {
	link := gate.Symlink{Path: path}
	out, err := r.git.Run(ctx, dir, "cat-file", "-s", id)
	if err != nil {
		return link, err
	}
	if link.Size, err = strconv.ParseInt(strings.TrimSpace(out), 10, 64); err != nil {
		return link, fmt.Errorf("cat-file -s %s: %w", id, err)
	}
	if link.Size <= gate.MaxSymlinkTarget {
		link.Target, err = r.git.Run(ctx, dir, "cat-file", "blob", id)
	}
	return link, err
}

// blobs lists the blobs that commit brings and the remote does not have, with their sizes and object ids. The
// sha256 sums are not read yet.
func (r *Relay) blobs(ctx context.Context, dir, commit string) ([]gate.Blob, []string, error) {
	out, err := r.git.Run(ctx, dir, "rev-list", "--objects", commit, "--not", "--glob="+upstreamRefs+"*")
	if err != nil {
		return nil, nil, err
	}
	paths := map[string]string{}
	var ids strings.Builder
	for line := range strings.Lines(out) {
		id, path, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		paths[id] = path
		ids.WriteString(id + "\n")
	}
	if ids.Len() == 0 {
		return nil, nil, nil
	}
	check, err := r.git.RunInput(ctx, dir, nil, strings.NewReader(ids.String()), "cat-file", "--batch-check=%(objecttype) %(objectname) %(objectsize)")
	if err != nil {
		return nil, nil, err
	}
	var blobs []gate.Blob
	var blobIDs []string
	for line := range strings.Lines(check) {
		var typ, id string
		var size int64
		if _, err := fmt.Sscan(line, &typ, &id, &size); err != nil {
			return nil, nil, fmt.Errorf("cat-file %q: %w", line, err)
		}
		if typ == "blob" {
			blobs = append(blobs, gate.Blob{Path: paths[id], Size: size})
			blobIDs = append(blobIDs, id)
		}
	}
	return blobs, blobIDs, nil
}

// blobHashes reads the sha256 of each blob's content, when the policy lists sample hashes. Blobs over the size limit
// are refused before, so only small blobs are read.
func (r *Relay) blobHashes(ctx context.Context, dir string, pol gate.Policy, blobs []gate.Blob, ids []string) error {
	if len(pol.SampleHashes) == 0 {
		return nil
	}
	for i, id := range ids {
		sum, err := r.hashBlob(ctx, dir, id)
		if err != nil {
			return err
		}
		blobs[i].SHA256 = sum
	}
	return nil
}

func (r *Relay) hashBlob(ctx context.Context, dir, id string) (string, error) {
	cmd := exec.CommandContext(ctx, r.git.Executable(), gitx.Args("cat-file", "blob", id)...) //nolint:gosec // G204: the relay builds the arguments.
	cmd.Dir = dir
	cmd.Env = r.git.Env()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, bufio.NewReader(out))
	if err := errors.Join(copyErr, cmd.Wait()); err != nil {
		return "", fmt.Errorf("cat-file blob %s: %w", id, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
