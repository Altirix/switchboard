// Package workspace is the workspace capability (docs/design.md, sections 3, 5.2, 5.3 and 8.2). It gives each
// session a directory: "scratch" is an empty folder, deleted at the end; "git" is a clone of the project's bare
// cache, on a branch of its own.
//
// In git mode each project has a bare cache at <project>/cache.git. A session clone uses the cache's objects
// through alternates, and has its own refs and config. The gateway moves commits from the clone into the cache
// with a fetch that only fast-forwards. The relay takes them from the cache to the remote.
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
)

// Name is the capability's name.
const Name = "workspace"

// ModeGit is the workspace that is a clone of the project's repository. The other one is "scratch".
const ModeGit = "git"

const valueKey = "workspace"

// Capability is the workspace capability of one kind.
type Capability struct {
	mode string
	// direct is true when no relay keeps the cache current: the gateway then fetches the project's repo itself.
	direct bool
	git    gitx.Git

	mu      sync.Mutex
	writers map[string]string      // project + "\x00" + branch: the session that writes it
	caches  map[string]*sync.Mutex // project: one cache operation at a time
	syncs   map[string]*flight     // project: the sync requests to the relay
}

// New makes the capability for a kind.
func New(env gateway.CapabilityEnv) (gateway.Capability, error) {
	return &Capability{
		mode:    env.Kind.Workspace,
		direct:  !env.Kind.Has("relay"),
		git:     gitx.Git{Path: env.Config.Git},
		writers: map[string]string{},
		caches:  map[string]*sync.Mutex{},
		syncs:   map[string]*flight{},
	}, nil
}

// Name gives the capability's name.
func (c *Capability) Name() string { return Name }

// state is what the capability keeps for one session.
type state struct {
	mu sync.Mutex
	// op makes one save or end step at a time.
	op sync.Mutex
	// Asked is what the agent asked for, before bind. Branch and the rest are fixed at bind.
	asked    request
	Branch   string `json:"branch,omitempty"`
	Base     string `json:"base,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	Derived  bool   `json:"derived,omitempty"`
	// Start is the commit that the clone started from, or "" for a new branch in an empty cache.
	Start string `json:"start,omitempty"`
	// Published is the last commit that reached the cache.
	Published string `json:"published,omitempty"`
	// publishSeq is the number of the branch_updated event of the last publish, or 0 when the session has not
	// published.
	publishSeq int64
	// capability is the git workspace that made the clone, or nil before bind.
	capability *Capability
}

// Branch gives the session's branch and whether it may write it. The branch is "" before the session binds.
func Branch(s *gateway.Session) (branch string, writable bool) {
	st := get(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.Branch, st.Branch != "" && !st.ReadOnly
}

// ErrNoClone says that the session has no clone it may write.
var ErrNoClone = errors.New("the session has no clone that it may write")

// Save commits every change of the session and publishes it, as workspace_save does. It gives the branch's commit
// and whether the cache changed.
func Save(ctx context.Context, s *gateway.Session, message string) (string, bool, error) {
	st := get(s)
	st.mu.Lock()
	c, ro := st.capability, st.ReadOnly
	st.mu.Unlock()
	if c == nil || ro {
		return "", false, ErrNoClone
	}
	return c.commitAndPublish(ctx, s, message)
}

// Published gives the branch and commit that the session published last, and the number of that event. ok is false
// when the session published nothing.
func Published(s *gateway.Session) (branch, commit string, seq int64, ok bool) {
	st := get(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.Branch, st.Published, st.publishSeq, st.publishSeq > 0
}

// SyncWait is how long a session waits for the relay to bring the cache up to date before it starts from the cache
// as it is.
var SyncWait = 20 * time.Second

type request struct {
	Branch   string `json:"branch"`
	Create   bool   `json:"create"`
	Base     string `json:"base"`
	ReadOnly bool   `json:"readonly"`
}

func get(s *gateway.Session) *state {
	if st, ok := s.Value(valueKey).(*state); ok {
		return st
	}
	st := &state{}
	s.SetValue(valueKey, st)
	return st
}

// CacheDir is the project's bare cache.
func CacheDir(projectDir string) string { return filepath.Join(projectDir, "cache.git") }

func (c *Capability) cacheLock(project string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.caches[project]
	if m == nil {
		m = &sync.Mutex{}
		c.caches[project] = m
	}
	return m
}

// EnsureCache makes the project's bare cache when it does not exist (docs/design.md, section 5.3).
func EnsureCache(ctx context.Context, g gitx.Git, projectDir string) (string, error) {
	cache := CacheDir(projectDir)
	return cache, gitx.EnsureBare(ctx, g, cache)
}

// Open reads ?branch= from the MCP address. It acts like an early workspace_checkout (docs/design.md, section 5.2).
func (c *Capability) Open(s *gateway.Session, query url.Values) error {
	b := query.Get("branch")
	if b == "" {
		return nil
	}
	if c.mode != ModeGit {
		return errors.New("this project has no git workspace, so ?branch= has no use")
	}
	return c.ask(context.Background(), s, request{Branch: b, Create: true})
}

// ask checks and keeps the agent's branch choice.
func (c *Capability) ask(ctx context.Context, s *gateway.Session, r request) error {
	if err := checkRequest(s.Project(), r); err != nil {
		return err
	}
	cache, err := c.cache(ctx, s)
	if err != nil {
		return err
	}
	if err := c.checkExists(ctx, cache, r); err != nil {
		return err
	}
	st := get(s)
	st.mu.Lock()
	st.asked = r
	st.mu.Unlock()
	return nil
}

// maxWritable is the longest branch that a session may write. A second writer gets "+" and six characters more,
// and the derived name must still pass gate.ValidBranch.
const maxWritable = gate.MaxBranchLen - len("+") - 6

// checkRequest checks the names in a request, without git.
func checkRequest(p gateway.Project, r request) error {
	if err := checkBranch(p, r.Branch, r.ReadOnly); err != nil {
		return err
	}
	if !r.ReadOnly && len(r.Branch) > maxWritable {
		return fmt.Errorf("a branch that a session writes has at most %d characters", maxWritable)
	}
	if r.Base != "" && !gate.ValidBranch(r.Base) {
		return fmt.Errorf("base %q is not a valid branch name", r.Base)
	}
	return nil
}

// checkBranch checks a branch that a session reads or writes. Crash recovery checks the saved branch with it too.
func checkBranch(p gateway.Project, branch string, readOnly bool) error {
	switch {
	case branch == "" || !gate.ValidBranch(branch):
		return fmt.Errorf("branch %q is not a valid branch name", branch)
	case readOnly:
		return nil
	case !strings.HasPrefix(branch, gate.AgentPrefix):
		return fmt.Errorf("a session writes only branches that start with %q; ask for readonly to read %q", gate.AgentPrefix, branch)
	case slices.Contains(p.ProtectedBranches(), branch):
		return fmt.Errorf("branch %q is protected; read it with readonly, or write a branch under %q", branch, gate.AgentPrefix)
	}
	return nil
}

// checkExists checks a request against the branches in the cache.
func (c *Capability) checkExists(ctx context.Context, cache string, r request) error {
	exists, err := c.branchExists(ctx, cache, r.Branch)
	if err != nil {
		return err
	}
	switch {
	case !exists && r.ReadOnly:
		return fmt.Errorf("branch %q does not exist, so it cannot be read", r.Branch)
	case !exists && !r.Create:
		return fmt.Errorf("branch %q does not exist; set create to make it", r.Branch)
	case exists && r.Base != "":
		return fmt.Errorf("branch %q exists, so base has no use", r.Branch)
	}
	if !exists && r.Base != "" {
		ok, err := c.branchExists(ctx, cache, r.Base)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("base %q does not exist", r.Base)
		}
	}
	return nil
}

func (c *Capability) branchExists(ctx context.Context, cache, b string) (bool, error) {
	id, err := c.git.RevParse(ctx, cache, "refs/heads/"+b)
	return id != "", err
}

// cache makes the cache when needed and, in direct mode, fetches the project's repo into it. With the relay, it asks
// the relay to sync without the cache lock, so a long wait does not stop the saves of other sessions.
func (c *Capability) cache(ctx context.Context, s *gateway.Session) (string, error) {
	if !c.direct {
		cache, err := EnsureCache(ctx, c.git, s.ProjectDir())
		if err != nil {
			return "", err
		}
		c.requestSync(ctx, s)
		return cache, nil
	}
	p := s.Project()
	lock := c.cacheLock(p.Name)
	lock.Lock()
	defer lock.Unlock()
	cache, err := EnsureCache(ctx, c.git, s.ProjectDir())
	if err != nil {
		return "", err
	}
	if p.Repo != "" {
		// No force and no prune: the cache also holds the sessions' branches, which the remote may not have yet. A
		// branch that moved in a way that is not a fast-forward stays as it is, and the fetch reports it.
		_, err := c.git.Run(ctx, cache, "-c", "protocol.https.allow=always", "fetch", "--quiet", "--no-tags",
			"--end-of-options", p.Repo, "refs/heads/*:refs/heads/*")
		if err != nil {
			s.Log().Warn("cannot fetch the project's repo; the cache may be old", "error", err.Error())
		}
	}
	return cache, nil
}

// requestSync asks the relay to fetch the remote into the cache, and waits for the report that answers the request
// (docs/design.md, section 8.2, step 1). A report for an earlier request or a timed sync may come from a fetch that
// started before the remote moved, so it does not count. A relay that does not answer in time is not fatal: the
// cache may be old.
//
// The requests of one project are coalesced: one request waits for its answer at a time, and the sessions that ask
// meanwhile share the next request.
func (c *Capability) requestSync(ctx context.Context, s *gateway.Session) {
	c.mu.Lock()
	f := c.syncs[s.Project().Name]
	if f == nil {
		f = &flight{}
		c.syncs[s.Project().Name] = f
	}
	c.mu.Unlock()
	call, start := f.join(s)
	if start {
		// The request outlives this caller: the others that share it still wait.
		go f.run(context.WithoutCancel(ctx), call)
	}
	ctx, cancel := context.WithTimeout(ctx, SyncWait)
	defer cancel()
	select {
	case <-call.done:
		if !call.answered {
			s.Log().Warn("the relay did not sync the cache in time; the cache may be old")
		}
	case <-ctx.Done():
		s.Log().Warn("the relay did not sync the cache in time; the cache may be old", "error", ctx.Err().Error())
	}
}

// flight holds the sync requests of one project. The running request waits for its answer. The queued request
// starts when the running one ends, so the fetch that answers it starts after its callers asked.
type flight struct {
	mu              sync.Mutex
	running, queued *syncCall
}

// syncCall is one sync request. s is the session that emits it. done closes when the answer comes or the wait ends.
// answered is set before done closes.
type syncCall struct {
	s        *gateway.Session
	done     chan struct{}
	answered bool
}

// join gives the request that answers a caller that asks now, and whether the caller must start it.
func (f *flight) join(s *gateway.Session) (*syncCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running == nil {
		f.running = &syncCall{s: s, done: make(chan struct{})}
		return f.running, true
	}
	if f.queued == nil {
		f.queued = &syncCall{s: s, done: make(chan struct{})}
	}
	return f.queued, false
}

// finish ends the running request. It gives the queued request, which runs next, or nil.
func (f *flight) finish() *syncCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.running.done)
	f.running, f.queued = f.queued, nil
	return f.running
}

// run asks the relay for each sync and waits up to SyncWait for its answer, until no request is queued. A sync that
// failed is an answer too: the session starts from the cache as it is.
func (f *flight) run(base context.Context, call *syncCall) {
	for call != nil {
		ctx, cancel := context.WithTimeout(base, SyncWait)
		_, err := call.s.RequestSync(ctx)
		if ctx.Err() == nil {
			err = nil
		}
		cancel()
		call.answered = err == nil
		call = f.finish()
	}
}

// Tools gives workspace_checkout and workspace_save.
func (c *Capability) Tools() []gateway.Tool {
	if c.mode != ModeGit {
		return nil
	}
	return []gateway.Tool{
		{
			Definition: json.RawMessage(`{"name":"workspace_checkout","description":"Choose the git branch of this session. Call it before any other tool of the server; after that the branch is fixed. Without it, the session works on a new branch agent/<client>-<id>. A branch that another live session writes gives you a derived branch <branch>+<id> from its tip. Only branches under agent/ can be written; set readonly to read any branch.","inputSchema":{"type":"object","properties":{"branch":{"type":"string","description":"The branch, such as agent/fix-parser."},"create":{"type":"boolean","description":"Make the branch when it does not exist."},"base":{"type":"string","description":"The branch to start a new branch from. Default: the project's base branch."},"readonly":{"type":"boolean","description":"Read the branch without writing it."}},"required":["branch"]}}`),
			Call:       c.checkout,
		},
		{
			Definition: json.RawMessage(`{"name":"workspace_save","description":"Commit every change in the workspace and push the branch. Call it after each result worth keeping. The end of the session also saves, as a WIP commit.","inputSchema":{"type":"object","properties":{"message":{"type":"string","description":"The commit message: what changed and why."}},"required":["message"]}}`),
			Call:       c.save,
		},
	}
}

func (c *Capability) checkout(ctx context.Context, s *gateway.Session, args json.RawMessage) (string, error) {
	r, err := kit.Args[request](args)
	if err != nil {
		return "", err
	}
	if s.State() != gateway.StateNew {
		b, _ := Branch(s)
		return "", fmt.Errorf("the session already works on branch %q. Save with workspace_save, then start a new session for another branch", b)
	}
	if err := c.ask(ctx, s, r); err != nil {
		return "", err
	}
	if r.ReadOnly {
		return fmt.Sprintf("The session reads branch %s when the server starts. It cannot save.", r.Branch), nil
	}
	return fmt.Sprintf("The session works on branch %s when the server starts.", r.Branch), nil
}

// maxMessage is the longest commit message of workspace_save, in bytes. git gets the message as one argument, and
// an error of git repeats its arguments.
const maxMessage = 8 << 10

func (c *Capability) save(ctx context.Context, s *gateway.Session, args json.RawMessage) (string, error) {
	a, err := kit.Args[struct {
		Message string `json:"message"`
	}](args)
	if err != nil {
		return "", err
	}
	a.Message = strings.TrimSpace(a.Message)
	switch {
	case a.Message == "":
		return "", errors.New("message is empty: say what changed and why")
	case len(a.Message) > maxMessage || strings.ContainsRune(a.Message, 0):
		return "", fmt.Errorf("message must be at most %d KiB of text", maxMessage>>10)
	}
	branch, writable := Branch(s)
	switch {
	case branch == "":
		return "", errors.New("the workspace does not exist yet: call a tool of the server first")
	case !writable:
		return "", errors.New("this session reads its branch and cannot save")
	}
	commit, changed, err := c.commitAndPublish(ctx, s, a.Message)
	if err != nil {
		return "", err
	}
	if !changed {
		return fmt.Sprintf("Nothing changed since the last save. Branch %s is at %s.", branch, short(commit)), nil
	}
	return fmt.Sprintf("Saved %s on branch %s.", short(commit), branch), nil
}

func short(id string) string {
	if id == "" {
		return "(no commit)"
	}
	return kit.Short(id)
}

// Status gives the workspace part of workspace_status.
func (c *Capability) Status(s *gateway.Session) any {
	st := get(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]any{"mode": c.mode}
	if c.mode == ModeGit {
		if st.Branch == "" {
			out["branch"] = st.asked.Branch
			out["bound"] = false
		} else {
			out["branch"], out["base"], out["readOnly"], out["derived"], out["published"] = st.Branch, st.Base, st.ReadOnly, st.Derived, st.Published
			out["start"] = st.Start
		}
	}
	return out
}
