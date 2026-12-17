// Package shared is the shared capability (docs/design.md, sections 9.3 and 9.5). Some units are shared state, such
// as an interface file that two boards use. The holder of a shared unit owns it. Others ask for a change with
// request_change. When the owner publishes a new version, each unit that needs it goes stale, and its holder gets
// a notice. sync_shared takes the new version, and the gate lets the branch push exactly that content.
package shared

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/units"
)

// Name is the capability's name.
const Name = "shared"

// The events of the capability.
const (
	EventChangeRequested = "change_requested"
	EventChangeResolved  = "change_resolved"
	EventSharedChanged   = "shared_changed"
)

// Limits of change requests (docs/design.md, section 16).
const (
	maxText    = 4000
	maxPatch   = 64 << 10
	maxOpen    = 500
	maxListed  = 100
	gitTimeout = 30 * time.Second
)

// Capability is the shared capability of one kind.
type Capability struct {
	cfg   gateway.SharedConfig
	units *unitscap.Manager
	store *store
	// records gives the conflicts of the records reducer, or is nil when the kind has no records.
	records *recordscap.Book
	git     gitx.Git
	// Now is the clock. Tests change it.
	Now func() time.Time
}

// New makes the capability for a kind.
func New(env gateway.CapabilityEnv) (gateway.Capability, error) {
	if env.Kind.Shared == nil {
		return nil, errors.New("the shared capability needs shared.units")
	}
	c := &Capability{
		cfg: *env.Kind.Shared, units: unitscap.Open(env.Config), store: open(env.Config.StateDir),
		git: gitx.Git{Path: env.Config.Git}, Now: time.Now,
	}
	if env.Kind.Records != nil {
		c.records = recordscap.OpenBook(env.Config)
	}
	if c.cfg.Staleness != gateway.StaleNotice {
		c.units.AddSubmitCheck(env.KindName, Name, c.fresh)
	}
	return c, nil
}

// fresh refuses the submit of a stale unit (docs/design.md, section 9.3).
func (c *Capability) fresh(_ context.Context, s *gateway.Session, u units.Unit) error {
	var marks []Stale
	err := c.store.read(s.Project().Name, func(st *State) { marks = slices.Clone(st.Stale[u.ID]) })
	if err != nil || len(marks) == 0 {
		return err
	}
	var needs []string
	for _, m := range marks {
		needs = append(needs, fmt.Sprintf("%s version %d (you have %d)", m.Shared, m.To, m.From))
	}
	return fmt.Errorf("it needs %s. Call sync_shared, check your work, and save. Then submit again", strings.Join(needs, ", "))
}

// Name gives the capability's name.
func (*Capability) Name() string { return Name }

// Tools gives request_change, list_changes, resolve_change and sync_shared.
func (c *Capability) Tools() []gateway.Tool {
	return []gateway.Tool{
		{
			Definition: json.RawMessage(`{"name":"request_change","description":"Ask the owner of a shared unit, such as an interface, for a change. You cannot change a shared unit that another session holds.","inputSchema":{"type":"object","properties":{"target":{"type":"string","description":"The shared unit's id from list_units."},"text":{"type":"string","description":"What to change and why."},"patch":{"type":"string","description":"An optional diff."}},"required":["target","text"]}}`),
			Call:       c.request,
		},
		{
			Definition: json.RawMessage(`{"name":"list_changes","description":"List change requests, newest first. With records, it also lists the conflicts of the lead's last merge of records.","inputSchema":{"type":"object","properties":{"status":{"type":"string","enum":["open","accepted","rejected","superseded"]},"target":{"type":"string"}}}}`),
			Call:       c.list,
		},
		{
			Definition: json.RawMessage(`{"name":"resolve_change","description":"Answer a change request to a shared unit that you hold. Accept it after you change the unit and save.","inputSchema":{"type":"object","properties":{"id":{"type":"string"},"status":{"type":"string","enum":["accepted","rejected","superseded"]},"note":{"type":"string"}},"required":["id","status"]}}`),
			Call:       c.resolve,
		},
		{
			Definition: json.RawMessage(`{"name":"sync_shared","description":"Take the latest published version of a shared unit into your workspace. It replaces your copy of its files. Save to keep it.","inputSchema":{"type":"object","properties":{"unit":{"type":"string","description":"The shared unit's id."}},"required":["unit"]}}`),
			Call:       c.sync,
		},
	}
}

// The arguments of the tools.
type (
	requestArgs struct {
		Target string `json:"target"`
		Text   string `json:"text"`
		Patch  string `json:"patch"`
	}
	listArgs struct {
		Status string `json:"status"`
		Target string `json:"target"`
	}
	resolveArgs struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	syncArgs struct {
		Unit string `json:"unit"`
	}
)

// args reads a tool's arguments, refusing unknown keys.
func args[T any](raw json.RawMessage) (T, error) {
	var v T
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		return v, fmt.Errorf("arguments: %w", err)
	}
	return v, nil
}

// lookup gives the project's units and its claims.
func (c *Capability) lookup(ctx context.Context, p gateway.Project) ([]units.Unit, []unitscap.Claim, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	list, err := c.units.Units(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	claims, err := c.units.Claims(p.Name)
	return list, claims, err
}

func isLead(l *unitscap.Lead, session string) bool { return l != nil && l.Session == session }

func holder(claims []unitscap.Claim, unit string) (unitscap.Claim, bool) {
	i := slices.IndexFunc(claims, func(c unitscap.Claim) bool { return c.Unit == unit && c.Parked.IsZero() })
	if i < 0 {
		return unitscap.Claim{}, false
	}
	return claims[i], true
}

// sharedUnit finds a shared unit by id.
func (c *Capability) sharedUnit(list []units.Unit, id string) (units.Unit, error) {
	u, ok := units.Find(list, id)
	switch {
	case !ok:
		return u, fmt.Errorf("%s is not a unit of this project: call list_units", id)
	case !c.cfg.IsShared(id):
		return u, fmt.Errorf("%s is not a shared unit. Claim it to change it", id)
	}
	return u, nil
}

func (c *Capability) request(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := args[requestArgs](raw)
	if err != nil {
		return "", err
	}
	switch {
	case strings.TrimSpace(a.Text) == "" || utf8.RuneCountInString(a.Text) > maxText:
		return "", fmt.Errorf("text must have 1 to %d characters", maxText)
	case len(a.Patch) > maxPatch:
		return "", fmt.Errorf("patch must be at most %d KiB", maxPatch>>10)
	}
	list, claims, err := c.lookup(ctx, s.Project())
	if err != nil {
		return "", err
	}
	if _, err := c.sharedUnit(list, a.Target); err != nil {
		return "", err
	}
	h, held := holder(claims, a.Target)
	if held && h.Session == s.ID() {
		return "", fmt.Errorf("you hold %s: change it yourself", a.Target)
	}
	branch, _ := workspace.Branch(s)
	ch := Change{Target: a.Target, From: s.ID(), Branch: branch, Client: s.Client(), Text: a.Text, Patch: a.Patch, Status: StatusOpen, Created: c.Now().UTC()}
	err = c.store.with(s.Project().Name, func(st *State) (bool, error) {
		open := 0
		for _, x := range st.Changes {
			if x.Status == StatusOpen {
				open++
			}
		}
		if open >= maxOpen {
			return false, fmt.Errorf("the project has %d open change requests, the most it may", maxOpen)
		}
		ch.ID = "c" + strconv.Itoa(st.Next)
		st.Next++
		st.Changes = append(st.Changes, ch)
		return true, nil
	})
	if err != nil {
		return "", err
	}
	s.Emit(gateway.Event{Type: EventChangeRequested, Branch: branch, Detail: ch.ID + " " + a.Target})
	if held && s.NotifySession(h.Session, fmt.Sprintf("change %s asks for a change to %s, which you hold: %q. Call list_changes, then resolve_change.", ch.ID, a.Target, clip(a.Text))) {
		return fmt.Sprintf("Change %s is open. The holder of %s has a notice.", ch.ID, a.Target), nil
	}
	return fmt.Sprintf("Change %s is open. No live session holds %s: its next holder sees the request.", ch.ID, a.Target), nil
}

// clip shortens a text for a notice.
func clip(s string) string {
	const n = 200
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "..."
}

func (c *Capability) list(_ context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := args[listArgs](raw)
	if err != nil {
		return "", err
	}
	var out []Change
	err = c.store.read(s.Project().Name, func(st *State) {
		for _, ch := range slices.Backward(st.Changes) {
			if (a.Status == "" || ch.Status == a.Status) && (a.Target == "" || ch.Target == a.Target) && len(out) < maxListed {
				out = append(out, ch)
			}
		}
	})
	if err != nil {
		return "", err
	}
	view := map[string]any{"changes": out}
	if c.records != nil {
		st, err := c.records.State(s.Project().Name)
		if err != nil {
			return "", err
		}
		view["recordConflicts"] = st.Conflicts
	}
	b, err := json.Marshal(view)
	return string(b), err
}

func (c *Capability) resolve(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := args[resolveArgs](raw)
	if err != nil {
		return "", err
	}
	if err := checkResolve(a.Status, a.Note); err != nil {
		return "", err
	}
	_, claims, err := c.lookup(ctx, s.Project())
	if err != nil {
		return "", err
	}
	lead, err := c.units.LeadOf(s.Project().Name)
	if err != nil {
		return "", err
	}
	may := func(ch Change) error {
		if h, ok := holder(claims, ch.Target); (!ok || h.Session != s.ID()) && !isLead(lead, s.ID()) {
			return fmt.Errorf("only the holder of %s or the lead may resolve change %s", ch.Target, ch.ID)
		}
		return nil
	}
	ch, err := resolveIn(c.store, s.Project().Name, a.ID, a.Status, a.Note, s.ID(), c.Now().UTC(), may)
	if err != nil {
		return "", err
	}
	branch, _ := workspace.Branch(s)
	s.Emit(gateway.Event{Type: EventChangeResolved, Branch: branch, Detail: ch.ID + " " + ch.Status})
	s.NotifySession(ch.From, ResolvedNotice(ch))
	return fmt.Sprintf("Change %s is %s.", ch.ID, ch.Status), nil
}

// checkResolve refuses a status or a note that a resolve may not set.
func checkResolve(status, note string) error {
	if !slices.Contains([]string{StatusAccepted, StatusRejected, StatusSuperseded}, status) {
		return errors.New("status must be accepted, rejected or superseded")
	}
	if utf8.RuneCountInString(note) > maxText {
		return fmt.Errorf("note must have at most %d characters", maxText)
	}
	return nil
}

// resolveIn resolves an open change of a project, when may allows it.
func resolveIn(st *store, project, id, status, note, by string, now time.Time, may func(Change) error) (Change, error) {
	var ch Change
	err := st.with(project, func(state *State) (bool, error) {
		i := slices.IndexFunc(state.Changes, func(x Change) bool { return x.ID == id })
		if i < 0 {
			return false, fmt.Errorf("%w: there is no change %s: call list_changes", ErrNoChange, id)
		}
		ch = state.Changes[i]
		if ch.Status != StatusOpen {
			return false, fmt.Errorf("change %s is %s already", id, ch.Status)
		}
		if err := may(ch); err != nil {
			return false, err
		}
		ch.Status, ch.Note, ch.Resolved, ch.ResolvedBy = status, note, now, by
		state.Changes[i] = ch
		return true, nil
	})
	return ch, err
}

// ErrNoChange says that a project has no change with the id.
var ErrNoChange = errors.New("no such change")

// ResolvedNotice is the notice that the session that asked for a change gets when the change is resolved.
func ResolvedNotice(ch Change) string {
	note := fmt.Sprintf("your change %s to %s is %s.", ch.ID, ch.Target, ch.Status)
	if ch.Note != "" {
		note += fmt.Sprintf(" Note: %q.", clip(ch.Note))
	}
	return note
}

// Book is the change requests of every project of a gateway, for the portal: the owner may resolve any of them.
type Book struct {
	store *store
	// Now is the clock. Tests change it.
	Now func() time.Time
}

// OpenBook gives the change requests of a gateway.
func OpenBook(cfg *gateway.Config) *Book { return &Book{store: open(cfg.StateDir), Now: time.Now} }

// Changes gives a project's change requests, newest first.
func (b *Book) Changes(project string) ([]Change, error) {
	var out []Change
	err := b.store.read(project, func(st *State) {
		out = slices.Clone(st.Changes)
		slices.Reverse(out)
	})
	return out, err
}

// Resolve resolves an open change as the owner.
func (b *Book) Resolve(project, id, status, note, by string) (Change, error) {
	if err := checkResolve(status, note); err != nil {
		return Change{}, err
	}
	return resolveIn(b.store, project, id, status, note, by, b.Now().UTC(), func(Change) error { return nil })
}

func (c *Capability) sync(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := args[syncArgs](raw)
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
	_ = c.store.read(s.Project().Name, func(st *State) {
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
	err = c.store.with(s.Project().Name, func(st *State) (bool, error) {
		changed := false
		for _, unit := range held {
			changed = st.clear(unit, u.ID) || changed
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
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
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
	var news []Stale
	err = c.store.with(p.Name, func(st *State) (bool, error) {
		var changed bool
		news, changed = c.record(st, list, held, trees, e, baseline)
		return changed, nil
	})
	if err != nil {
		s.Log().Error("shared: cannot save", "error", err.Error())
		return
	}
	for _, n := range news {
		c.announce(s, list, claims, n, e.Branch)
	}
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
// clears the marks of the session's other units that now have the latest version.
func (c *Capability) record(st *State, list []units.Unit, held []string, trees map[string]map[string]entry, e gateway.Event, baseline func(units.Unit) map[string]entry) ([]Stale, bool) {
	var news []Stale
	changed := false
	for _, id := range held {
		files, ok := trees[id]
		if !ok {
			changed = st.clearHeld(id, trees) || changed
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
	return news, changed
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
func (c *Capability) Policy(p gateway.Project, branch string, pol *gate.Policy) error {
	var stale []string
	err := c.store.read(p.Name, func(st *State) {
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
	return c.denyStale(p, branch, stale, pol)
}

// denyStale denies the paths of the stale units that branch holds, with staleness "push".
func (c *Capability) denyStale(p gateway.Project, branch string, stale []string, pol *gate.Policy) error {
	list, claims, err := c.lookup(context.Background(), p)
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

// Status gives the stale marks of the session's units and the open change requests that it should know of.
func (c *Capability) Status(s *gateway.Session) any {
	claims, err := c.units.Claims(s.Project().Name)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	held := heldBy(claims, s.ID())
	stale := map[string][]Stale{}
	var toYou, fromYou []string
	err = c.store.read(s.Project().Name, func(st *State) {
		for _, u := range held {
			if m := st.Stale[u]; len(m) > 0 {
				stale[u] = slices.Clone(m)
			}
		}
		for _, ch := range st.Changes {
			switch {
			case ch.Status != StatusOpen:
			case slices.Contains(held, ch.Target):
				toYou = append(toYou, ch.ID)
			case ch.From == s.ID():
				fromYou = append(fromYou, ch.ID)
			}
		}
	})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"stale": stale, "changesToYou": toYou, "changesFromYou": fromYou}
}
