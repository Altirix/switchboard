package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/guard"
)

// Prepare makes the session's clone (docs/design.md, section 5.2). A scratch workspace needs nothing: the gateway
// has made the empty work directory.
func (c *Capability) Prepare(ctx context.Context, s *gateway.Session) error {
	if c.mode != ModeGit {
		return nil
	}
	cache, err := c.cache(ctx, s)
	if err != nil {
		return err
	}
	st := get(s)
	st.mu.Lock()
	asked := st.asked
	st.mu.Unlock()
	b, err := c.choose(ctx, s, cache, asked)
	if err != nil {
		return err
	}
	if err := c.clone(ctx, s, cache, b); err != nil {
		c.Release(s)
		return err
	}
	st.mu.Lock()
	st.Branch, st.Base, st.ReadOnly, st.Derived, st.Published, st.Start = b.branch, b.base, b.readOnly, b.derived, b.start, b.start
	st.capability = c
	saved := st.saved()
	st.mu.Unlock()
	s.Log().Info("workspace ready", "branch", b.branch, "start", b.start, "readOnly", b.readOnly, "derived", b.derived)
	return guard.WriteFile(filepath.Join(s.PrivateDir(), stateFile), saved)
}

// stateFile keeps the workspace's state of a session for crash recovery. It is in the session's private directory,
// which the session cannot write.
const stateFile = "workspace.json"

// gitDir is the git directory of the session's clone. It is in the session's private directory, so the session
// cannot change its config, hooks, refs or alternates. The work tree has no .git (docs/design.md, section 5.3).
func gitDir(s *gateway.Session) string { return filepath.Join(s.PrivateDir(), "git") }

// repo gives git for the session's clone.
func (c *Capability) repo(s *gateway.Session) gitx.Git { return c.git.Repo(gitDir(s), s.Workdir()) }

// saved gives the state as JSON. It needs st.mu.
func (st *state) saved() []byte {
	b, _ := json.Marshal(st) // only strings and booleans: it cannot fail
	return append(b, '\n')
}

// Recover reads the state of an orphaned session back, and takes its branch's writer lease again, so that its end
// path can make the WIP commit and publish it (docs/design.md, section 5.6). It checks the branch with the rules of
// workspace_checkout, so a state that names a protected branch parks the session.
func (c *Capability) Recover(s *gateway.Session) error {
	if c.mode != ModeGit {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(s.PrivateDir(), stateFile))
	if err != nil {
		return err
	}
	st := get(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := json.Unmarshal(b, st); err != nil {
		return err
	}
	if st.Branch == "" {
		return errors.New("the saved state names no branch")
	}
	if err := checkBranch(s.Project(), st.Branch, st.ReadOnly); err != nil {
		return fmt.Errorf("the saved state: %w", err)
	}
	st.capability = c
	if !st.ReadOnly {
		c.mu.Lock()
		c.writers[leaseKey(s.Project().Name, st.Branch)] = s.ID()
		c.mu.Unlock()
	}
	return nil
}

// binding is the branch that a session gets.
type binding struct {
	branch, base string
	// start is the commit to check out, or "" for a new branch in an empty cache.
	start             string
	readOnly, derived bool
}

// DefaultBranch is the branch of a session that asked for none: agent/<client>-<first six of the id>.
func DefaultBranch(client, id string) string {
	return gate.AgentPrefix + Slug(client) + "-" + shortID(id)
}

// Slug makes a client name safe for a branch: lower-case letters, digits and hyphens, at most 24 runes.
func Slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if b.Len() >= 24 {
			break
		}
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		switch {
		case ok:
			b.WriteRune(r)
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "agent"
	}
	return out
}

func shortID(id string) string {
	return strings.ToLower(id[:min(6, len(id))])
}

func leaseKey(project, branch string) string { return project + "\x00" + branch }

// choose fixes the session's branch and takes the writer lease (docs/design.md, section 5.3: one writer per branch).
func (c *Capability) choose(ctx context.Context, s *gateway.Session, cache string, asked request) (binding, error) {
	p := s.Project()
	if asked.ReadOnly {
		id, err := c.git.RevParse(ctx, cache, "refs/heads/"+asked.Branch)
		if err != nil {
			return binding{}, err
		}
		if id == "" {
			return binding{}, fmt.Errorf("branch %q does not exist, so it cannot be read", asked.Branch)
		}
		return binding{branch: asked.Branch, start: id, readOnly: true}, nil
	}
	b := binding{branch: asked.Branch, base: asked.Base}
	if b.branch == "" {
		b.branch = DefaultBranch(s.Client(), s.ID())
	}
	if b.base == "" {
		b.base = p.BaseBranch
	}
	c.mu.Lock()
	if other, held := c.writers[leaseKey(p.Name, b.branch)]; held && other != s.ID() {
		// Another live session writes the branch. This one starts from its last published commit, on a branch of
		// its own.
		// checkRequest keeps the asked branch short enough that the derived name is a valid branch.
		b.base, b.branch, b.derived = b.branch, b.branch+"+"+shortID(s.ID()), true
	}
	c.writers[leaseKey(p.Name, b.branch)] = s.ID()
	c.mu.Unlock()
	from := b.branch
	if b.derived {
		from = b.base
	}
	id, err := c.git.RevParse(ctx, cache, "refs/heads/"+from)
	if err == nil && id == "" {
		id, err = c.git.RevParse(ctx, cache, "refs/heads/"+p.BaseBranch)
	}
	if err != nil {
		c.Release(s)
		return binding{}, err
	}
	b.start = id
	return b, nil
}

// clone makes <session>/work: a clone that reads the cache's objects through alternates, with no remote, so
// nothing in it can reach the cache or the network by itself. Its git directory is in the private directory. The
// .git file that clone writes in the work tree is deleted: the session gets the files, not the repository.
func (c *Capability) clone(ctx context.Context, s *gateway.Session, cache string, b binding) error {
	work := s.Workdir()
	if _, err := c.git.Run(ctx, filepath.Dir(work), "clone", "--quiet", "--shared", "--no-checkout",
		"--separate-git-dir="+gitDir(s), "--", cache, work); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(work, ".git")); err != nil {
		return fmt.Errorf("clone: %w", err)
	}
	var head []string
	switch {
	case b.readOnly:
		head = []string{"checkout", "--quiet", "--detach", b.start}
	case b.start != "":
		head = []string{"checkout", "--quiet", "--no-track", "-B", b.branch, b.start}
	default:
		head = []string{"symbolic-ref", "HEAD", "refs/heads/" + b.branch}
	}
	return c.repo(s).RunSteps(ctx, work, head, []string{"remote", "remove", "origin"}, []string{"config", "gc.auto", "0"})
}

// commit commits every change of the work tree to ref, and gives the commit of ref. With no change it makes none.
//
// The session can make a git repository inside its work tree. git add, status and commit start a git process in such a
// repository when it is a submodule of the index, and that process reads the session's config, which can name a
// command to run. So add leaves out the submodules of the index, and the other commands do not read the work tree. A
// session cannot change a submodule: the gate refuses one too.
func commit(ctx context.Context, s *gateway.Session, g gitx.Git, ref, message string) (string, error) {
	work := s.Workdir()
	index, err := g.Run(ctx, work, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	paths := []string{"."}
	for entry := range strings.SplitSeq(index, "\x00") {
		if meta, path, _ := strings.Cut(entry, "\t"); strings.HasPrefix(meta, "160000 ") {
			paths = append(paths, ":(top,exclude,literal)"+path)
		}
	}
	// git looks at each file and then opens it by its name, so the session must not swap in a link in between.
	if err := s.Paused(ctx, func(ctx context.Context) error {
		_, err := g.RunInput(ctx, work, nil, strings.NewReader(strings.Join(paths, "\x00")), "add", "--all", "--pathspec-from-file=-", "--pathspec-file-nul")
		return err
	}); err != nil {
		return "", err
	}
	head, err := g.RevParse(ctx, work, ref)
	if err != nil {
		return "", err
	}
	_, err = g.Run(ctx, work, "diff", "--cached", "--quiet", "--ignore-submodules=none")
	if !gitx.IsExit(err, 1) { // 1 means that the index has a change.
		return head, err
	}
	tree, err := g.Run(ctx, work, "write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", "-F", "-"}
	if head != "" {
		args = append(args, "-p", head)
	}
	id, err := g.RunInput(ctx, work, nil, strings.NewReader(message), append(args, strings.TrimSpace(tree))...)
	if err != nil {
		return "", err
	}
	id = strings.TrimSpace(id)
	_, err = g.Run(ctx, work, "update-ref", ref, id, head)
	return id, err
}

// commitAndPublish commits every change in the work tree, then moves the branch in the cache to the new commit.
// The move only fast-forwards. It gives the branch's commit and whether the cache changed.
func (c *Capability) commitAndPublish(ctx context.Context, s *gateway.Session, message string) (string, bool, error) {
	st := get(s)
	st.op.Lock()
	defer st.op.Unlock()
	st.mu.Lock()
	branch, published := st.Branch, st.Published
	st.mu.Unlock()
	msg := fmt.Sprintf("%s\n\nSwitchboard-Session: %s\nSwitchboard-Client: %s\n", message, s.ID(), s.Client())
	head, err := commit(ctx, s, c.repo(s), "refs/heads/"+branch, msg)
	if err != nil {
		return "", false, err
	}
	if head == "" || head == published {
		return head, false, nil
	}
	if err := c.publish(ctx, s, branch); err != nil {
		return head, false, err
	}
	e := s.Emit(gateway.Event{Type: gateway.EventBranchUpdated, Branch: branch, Commit: head})
	st.mu.Lock()
	st.Published, st.publishSeq = head, e.Seq
	st.mu.Unlock()
	return head, true, nil
}

// errNotFastForward says that the cache's branch moved in a way that this session's commit does not contain.
var errNotFastForward = errors.New("the branch in the cache has commits that this session does not have")

// publish fetches the branch from the clone's git directory into the cache.
func (c *Capability) publish(ctx context.Context, s *gateway.Session, branch string) error {
	lock := c.cacheLock(s.Project().Name)
	lock.Lock()
	defer lock.Unlock()
	ref := "refs/heads/" + branch
	_, err := c.git.Run(ctx, CacheDir(s.ProjectDir()), "fetch", "--no-tags", "--end-of-options", gitDir(s), ref+":"+ref)
	if err != nil && strings.Contains(err.Error(), "(non-fast-forward)") {
		return fmt.Errorf("%w: %w", errNotFastForward, err)
	}
	return err
}

// End makes a WIP commit of what is left and publishes it (docs/design.md, section 5.5). An error parks the session.
func (c *Capability) End(ctx context.Context, s *gateway.Session, reason string) error {
	if c.mode != ModeGit {
		return nil
	}
	if _, writable := Branch(s); !writable {
		return nil // a read-only session, or one that never bound
	}
	_, _, err := c.commitAndPublish(ctx, s, fmt.Sprintf("WIP: session %s (%s)", s.ID(), reason))
	return err
}

// Release frees the session's writer lease.
func (c *Capability) Release(s *gateway.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.writers, func(_, id string) bool { return id == s.ID() })
}
