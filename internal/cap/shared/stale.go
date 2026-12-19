package shared

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/cap/kit"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

// This file is the stale checks: it tracks which trees each session holds and refuses calls on a stale tree.

func (c *Capability) sync(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := kit.Args[syncArgs](raw)
	if err != nil {
		return "", err
	}
	if _, writable := workspace.Branch(s); !writable {
		return "", workspace.ErrNoClone
	}
	list, claims, err := c.lookup(ctx, s.Project())
	if err != nil {
		return "", err
	}
	u, err := c.sharedUnit(list, a.Unit)
	if err != nil {
		return "", err
	}
	var v Version
	_ = c.store.read(ctx, s.Project().Name, func(st *State) {
		if p := st.Units[u.ID]; p != nil {
			v = *p
		}
	})
	if v.Number == 0 {
		return "", fmt.Errorf("%s has no published version yet: your copy is the base branch's", u.ID)
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cache := workspace.CacheDir(s.ProjectDir())
	files, err := tree(ctx, c.git, cache, v.Commit, u.Paths)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := write(ctx, c.git, cache, root, u.Paths, files); err != nil {
		return "", err
	}
	held := heldBy(claims, s.ID())
	branch, _ := workspace.Branch(s)
	err = c.store.with(ctx, s.Project().Name, func(st *State) (bool, error) {
		changed := false
		for _, unit := range held {
			changed = st.clear(unit, u.ID) || changed
		}
		if cur := st.Units[u.ID]; cur != nil && cur.Number == v.Number && !slices.Contains(cur.Branches, branch) {
			cur.Branches, changed = append(cur.Branches, branch), true
		}
		return changed, nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Your workspace has %s version %d from branch %s: %d files. Check your work against it, then save.", u.ID, v.Number, v.Branch, len(files)), nil
}

// needs reports whether a unit needs a shared unit, by the kind's rules or by the unit's requires in the plan.
func (c *Capability) needs(list []units.Unit, unit, shared string) bool {
	if c.cfg.Needs(unit, shared) {
		return true
	}
	u, ok := units.Find(list, unit)
	return ok && unit != shared && c.cfg.IsShared(shared) && slices.Contains(u.Requires, shared)
}

func heldBy(claims []unitscap.Claim, session string) []string {
	var out []string
	for _, cl := range claims {
		if cl.Session == session {
			out = append(out, cl.Unit)
		}
	}
	return out
}

// Observe finds a new version of each shared unit that a session publishes, and marks the units that need it stale.
// It also clears the stale marks of the session's units when the session publishes the latest version.
func (c *Capability) Observe(s *gateway.Session, e gateway.Event) {
	if e.Type != gateway.EventBranchUpdated {
		return
	}
	ctx, cancel := context.WithTimeout(s.Context(), gitTimeout)
	defer cancel()
	p := s.Project()
	list, claims, err := c.lookup(ctx, p)
	if err != nil {
		s.Log().Error("shared: cannot read the units", "error", err.Error())
		return
	}
	held := heldBy(claims, s.ID())
	cache := workspace.CacheDir(s.ProjectDir())
	trees := c.trees(ctx, s, cache, e.Commit, list, held)
	if len(trees) == 0 {
		return
	}
	base, _ := c.git.RevParse(ctx, cache, "refs/heads/"+p.BaseBranch)
	baseline := func(u units.Unit) map[string]entry {
		files, _ := tree(ctx, c.git, cache, base, u.Paths) // no base branch, or too large: compare with nothing
		return files
	}
	descends, err := c.descends(ctx, cache, p.Name, e.Commit, list, trees, baseline)
	if err != nil {
		s.Log().Error("shared: cannot compare with the versions", "error", err.Error()) // Such a unit is not published.
	}
	var news []Stale
	var behind []string
	err = c.store.withClaims(ctx, p.Name, func(st *State, t *unitscap.Table) (bool, error) {
		// A unit that the session let go since the lookup is not published.
		still := slices.DeleteFunc(slices.Clone(held), func(id string) bool { h, ok := t.Holder(id); return !ok || h.Session != s.ID() })
		var changed bool
		news, behind, changed = c.record(st, list, still, trees, e, baseline, descends)
		return changed, nil
	})
	if err != nil {
		s.Log().Error("shared: cannot save", "error", err.Error())
		return
	}
	for _, n := range news {
		c.announce(s, list, claims, n, e.Branch)
	}
	for _, id := range behind {
		s.Notify(fmt.Sprintf("this branch changes %s, but it does not have its latest version. The change is not published: "+
			"it would undo that version. Call sync_shared with unit %s, then save again.", id, id))
	}
}

// descends gives, for each shared unit in trees that has a version, the version's commit when commit has that
// version: it descends from the version's commit, or the base branch has the version's files, as after a squash
// merge. A version may only follow the one before it: a branch that lacks it would undo it.
func (c *Capability) descends(ctx context.Context, cache, project, commit string, list []units.Unit, trees map[string]map[string]entry,
	baseline func(units.Unit) map[string]entry,
) (map[string]string, error) {
	versions := map[string]Version{}
	if err := c.store.read(ctx, project, func(st *State) {
		for id := range trees {
			if v := st.Units[id]; v != nil {
				versions[id] = *v
			}
		}
	}); err != nil {
		return nil, err
	}
	out := map[string]string{}
	var errs []error
	for id, v := range versions {
		ok, err := c.git.IsAncestor(ctx, cache, v.Commit, commit)
		if u, found := units.Find(list, id); !ok && found {
			ok = maps.Equal(ids(baseline(u)), v.Files)
		}
		if ok {
			out[id] = v.Commit
		}
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

// trees reads the files of each shared unit at a commit: the ones that the session holds, and the ones that its
// units need.
func (c *Capability) trees(ctx context.Context, s *gateway.Session, cache, commit string, list []units.Unit, held []string) map[string]map[string]entry {
	out := map[string]map[string]entry{}
	for _, u := range list {
		if !c.cfg.IsShared(u.ID) || !slices.ContainsFunc(held, func(h string) bool { return h == u.ID || c.needs(list, h, u.ID) }) {
			continue
		}
		files, err := tree(ctx, c.git, cache, commit, u.Paths)
		if err != nil {
			s.Log().Error("shared: cannot read the tree", "unit", u.ID, "error", err.Error())
			continue
		}
		out[u.ID] = files
	}
	return out
}

// record publishes each shared unit that the session holds and marks the units that need a new version. It also
// clears the marks of the session's other units that now have the latest version. A unit whose latest version is not
// in descends is not published: it is behind.
func (c *Capability) record(st *State, list []units.Unit, held []string, trees map[string]map[string]entry, e gateway.Event,
	baseline func(units.Unit) map[string]entry, descends map[string]string,
) (news []Stale, behind []string, changed bool) {
	for _, id := range held {
		files, ok := trees[id]
		if !ok {
			changed = st.clearHeld(id, trees) || changed
			continue
		}
		if v := st.Units[id]; v != nil && !v.follows(e.Branch, descends, id) && !maps.Equal(ids(files), v.Files) {
			behind = append(behind, id)
			continue
		}
		u, _ := units.Find(list, id)
		if n, ok := c.publish(st, u, files, e, baseline); ok {
			news, changed = append(news, n), true
		}
	}
	for _, n := range news {
		for _, u := range list {
			if c.needs(list, u.ID, n.Shared) {
				st.mark(u.ID, n.Shared, n.From, n.To)
			}
		}
	}
	return news, behind, changed
}

// clearHeld drops each stale mark of unit whose shared unit has the latest version in trees.
func (st *State) clearHeld(unit string, trees map[string]map[string]entry) bool {
	changed := false
	for _, m := range slices.Clone(st.Stale[unit]) {
		if v, files := st.Units[m.Shared], trees[m.Shared]; v != nil && files != nil && maps.Equal(ids(files), v.Files) {
			changed = st.clear(unit, m.Shared) || changed
		}
	}
	return changed
}

// publish records files as the next version of u, when they differ from the latest one, or from the base branch when
// there is none.
func (c *Capability) publish(st *State, u units.Unit, files map[string]entry, e gateway.Event, baseline func(units.Unit) map[string]entry) (Stale, bool) {
	now := ids(files)
	prev := st.Units[u.ID]
	var before map[string]string
	var gone []string
	if prev != nil {
		before, gone = prev.Files, prev.Gone
	} else {
		before = ids(baseline(u))
	}
	if maps.Equal(now, before) {
		return Stale{}, false
	}
	for name := range before {
		if _, ok := now[name]; !ok && !slices.Contains(gone, name) {
			gone = append(gone, name)
		}
	}
	gone = slices.DeleteFunc(gone, func(name string) bool { _, ok := now[name]; return ok })
	slices.Sort(gone)
	from := 0
	if prev != nil {
		from = prev.Number
	}
	if st.Units == nil {
		st.Units = map[string]*Version{}
	}
	st.Units[u.ID] = &Version{Number: from + 1, Branch: e.Branch, Commit: e.Commit, Time: c.Now().UTC(), Files: now, Gone: gone}
	return Stale{Shared: u.ID, From: from, To: from + 1}, true
}

// announce emits the event of a new version and gives a notice to each live holder of a unit that needs it.
func (c *Capability) announce(s *gateway.Session, list []units.Unit, claims []unitscap.Claim, n Stale, branch string) {
	s.Emit(gateway.Event{Type: EventSharedChanged, Branch: branch, Detail: fmt.Sprintf("%s %d", n.Shared, n.To)})
	for _, u := range list {
		if !c.needs(list, u.ID, n.Shared) {
			continue
		}
		if h, ok := holder(claims, u.ID); ok && h.Session != s.ID() {
			s.NotifySession(h.Session, fmt.Sprintf("%s changed from version %d to %d on branch %s. Your unit %s needs it. Call sync_shared with unit %s, then check your work.",
				n.Shared, n.From, n.To, branch, u.ID, n.Shared))
		}
	}
}

// Policy lets a branch push the published version of each shared unit, so a session can take it with sync_shared.
func (c *Capability) Policy(ctx context.Context, p gateway.Project, branch string, pol *gate.Policy) error {
	var stale []string
	err := c.store.read(ctx, p.Name, func(st *State) {
		for _, v := range st.Units {
			if pol.Shared == nil {
				pol.Shared = map[string]string{}
			}
			maps.Copy(pol.Shared, v.Files)
			for _, name := range v.Gone {
				pol.Shared[name] = strings.Repeat("0", len(v.Commit))
			}
		}
		for unit := range st.Stale {
			stale = append(stale, unit)
		}
	})
	if err != nil || c.cfg.Staleness != gateway.StalePush || len(stale) == 0 {
		return err
	}
	return c.denyStale(ctx, p, branch, stale, pol)
}

// denyStale denies the paths of the stale units that branch holds, with staleness "push".
func (c *Capability) denyStale(ctx context.Context, p gateway.Project, branch string, stale []string, pol *gate.Policy) error {
	list, claims, err := c.lookup(ctx, p)
	if err != nil {
		return err
	}
	for _, id := range stale {
		h, held := holder(claims, id)
		u, ok := units.Find(list, id)
		if held && ok && h.Branch == branch {
			pol.DeniedPaths = append(pol.DeniedPaths, u.Paths...)
		}
	}
	return nil
}
