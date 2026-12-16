package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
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
	st.Branch, st.Base, st.ReadOnly, st.Derived, st.Published = b.branch, b.base, b.readOnly, b.derived, b.start
	st.capability = c
	saved := st.saved()
	st.mu.Unlock()
	s.Log().Info("workspace ready", "branch", b.branch, "start", b.start, "readOnly", b.readOnly, "derived", b.derived)
	return gateway.WriteFileAtomic(filepath.Join(s.Dir(), stateFile), saved)
}

// stateFile keeps the workspace's state of a session for crash recovery.
const stateFile = "workspace.json"

// saved gives the state as JSON. It needs st.mu.
func (st *state) saved() []byte {
	b, _ := json.Marshal(st) // only strings and booleans: it cannot fail
	return append(b, '\n')
}

// Recover reads the state of an orphaned session back, and takes its branch's writer lease again, so that its end
// path can make the WIP commit and publish it (docs/design.md, section 5.6).
func (c *Capability) Recover(s *gateway.Session) error {
	if c.mode != ModeGit {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(s.Dir(), stateFile))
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
// nothing in it can reach the cache or the network by itself.
func (c *Capability) clone(ctx context.Context, s *gateway.Session, cache string, b binding) error {
	work := s.Workdir()
	if _, err := c.git.Run(ctx, filepath.Dir(work), "clone", "--quiet", "--shared", "--no-checkout", "--", cache, work); err != nil {
		return err
	}
	steps := [][]string{}
	switch {
	case b.readOnly:
		steps = append(steps, []string{"checkout", "--quiet", "--detach", b.start})
	case b.start != "":
		steps = append(steps, []string{"checkout", "--quiet", "--no-track", "-B", b.branch, b.start})
	default:
		steps = append(steps, []string{"symbolic-ref", "HEAD", "refs/heads/" + b.branch})
	}
	steps = append(steps, []string{"remote", "remove", "origin"}, []string{"config", "gc.auto", "0"})
	for _, args := range steps {
		if _, err := c.git.Run(ctx, work, args...); err != nil {
			return err
		}
	}
	return nil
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
	work := s.Workdir()
	if _, err := c.git.Run(ctx, work, "add", "--all"); err != nil {
		return "", false, err
	}
	status, err := c.git.Run(ctx, work, "status", "--porcelain=v1", "--untracked-files=no")
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(status) != "" {
		msg := fmt.Sprintf("%s\n\nSwitchboard-Session: %s\nSwitchboard-Client: %s\n", message, s.ID(), s.Client())
		if _, err := c.git.Run(ctx, work, "commit", "--quiet", "--no-verify", "--cleanup=verbatim", "-m", msg); err != nil {
			return "", false, err
		}
	}
	head, err := c.git.RevParse(ctx, work, "refs/heads/"+branch)
	if err != nil {
		return "", false, err
	}
	if head == "" || head == published {
		return head, false, nil
	}
	if err := c.publish(ctx, s, work, branch); err != nil {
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

func (c *Capability) publish(ctx context.Context, s *gateway.Session, work, branch string) error {
	lock := c.cacheLock(s.Project().Name)
	lock.Lock()
	defer lock.Unlock()
	ref := "refs/heads/" + branch
	_, err := c.git.Run(ctx, CacheDir(s.ProjectDir()), "fetch", "--no-tags", "--end-of-options", work, ref+":"+ref)
	if err != nil {
		if strings.Contains(err.Error(), "(non-fast-forward)") {
			return fmt.Errorf("%w: %w", errNotFastForward, err)
		}
		return err
	}
	return nil
}

// End makes a WIP commit of what is left and publishes it (docs/design.md, section 5.5). An error parks the session.
func (c *Capability) End(ctx context.Context, s *gateway.Session, reason string) error {
	if c.mode != ModeGit {
		return nil
	}
	st := get(s)
	st.mu.Lock()
	branch, ro := st.Branch, st.ReadOnly
	st.mu.Unlock()
	if ro {
		return nil
	}
	if branch == "" {
		return nil // the session never bound
	}
	_, _, err := c.commitAndPublish(ctx, s, fmt.Sprintf("WIP: session %s (%s)", s.ID(), reason))
	return err
}

// Release frees the session's writer lease.
func (c *Capability) Release(s *gateway.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, id := range c.writers {
		if id == s.ID() {
			delete(c.writers, k)
		}
	}
}
