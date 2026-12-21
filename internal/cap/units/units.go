// Package units is the units capability: sessions claim units of work, and the gateway checks the claims on tool
// arguments and on push (docs/design.md, section 9). The model is in internal/units.
package units

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/Altirix/switchboard/internal/cap/kit"
	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

// Name is the capability's name.
const Name = "units"

// EventClaimed and EventReleased are the events of a claim.
const (
	EventClaimed  = "unit_claimed"
	EventReleased = "unit_released"
)

// Capability is the units capability of one kind.
type Capability struct {
	m   *Manager
	cfg gateway.UnitsConfig
	// relay keeps the relay's reports when the kind's pushes go through the relay, or is nil. release_unit then
	// waits for the push.
	relay *relaycap.Book
	// servers holds the binds of each session's server, as *server by session id.
	servers sync.Map
}

// New gives the capability's factory. Every kind shares the manager m.
func New(m *Manager) gateway.Factory {
	return func(env gateway.CapabilityEnv) (gateway.Capability, error) {
		c := &Capability{m: m, relay: m.relayOf(env.Kind)}
		if env.Kind.Units != nil {
			c.cfg = *env.Kind.Units
		}
		return c, nil
	}
}

// Name gives the capability's name.
func (*Capability) Name() string { return Name }

// Tools gives list_units, claim_unit and release_unit.
func (c *Capability) Tools() []gateway.Tool {
	return []gateway.Tool{
		{
			Definition: json.RawMessage(`{"name":"list_units","description":"List the project's units of work and who holds each. A tool that changes a unit's files claims the unit for you, so you only need this to plan, or when a call is refused.","inputSchema":{"type":"object"}}`),
			Call:       c.list,
		},
		{
			Definition: json.RawMessage(`{"name":"claim_unit","description":"Claim a unit before you work on it. Only one session holds a unit at a time.","inputSchema":{"type":"object","properties":{"unit":{"type":"string","description":"The unit id from list_units."}},"required":["unit"]}}`),
			Call:       c.claim,
		},
		{
			Definition: json.RawMessage(`{"name":"plan_units","description":"Only for the lead: change the plan of units. create, remove and set_requires write .sessions/units.json in your workspace: save, then merge your branch into the base branch, and the units change. assign keeps a unit for a client name or branch at once.","inputSchema":{"type":"object","properties":{"action":{"type":"string","enum":["create","remove","set_requires","assign"]},"unit":{"type":"string"},"paths":{"type":"array","items":{"type":"string"},"description":"For create: what the unit covers. dir/ covers a folder."},"ranges":{"type":"array","items":{"type":"string"},"description":"For create: spans of addresses that the unit covers, such as 0x1000-0x2000. The end is not in the span."},"sample":{"type":"string","description":"For create, with ranges: the sample that the ranges are in."},"requires":{"type":"array","items":{"type":"string"},"description":"For create and set_requires: the shared units that it needs."},"to":{"type":"string","description":"For assign: a client name or branch. Empty drops the reservation."}},"required":["action","unit"]}}`),
			Call:       c.plan,
		},
		{
			Definition: json.RawMessage(`{"name":"release_unit","description":"Save and push your work, then give a unit back so another session can take it.","inputSchema":{"type":"object","properties":{"unit":{"type":"string","description":"The unit id."}},"required":["unit"]}}`),
			Call:       c.release,
		},
		{
			Definition: json.RawMessage(`{"name":"unit_submit","description":"Mark a unit that you hold as ready for review. It runs the project's checks, saves and pushes your work, and tells the owner. It refuses while a check fails or a shared unit that the unit needs has a newer version.","inputSchema":{"type":"object","properties":{"unit":{"type":"string","description":"The unit id."}},"required":["unit"]}}`),
			Call:       c.submit,
		},
	}
}

// unitView is a unit as list_units gives it.
type unitView struct {
	ID     string   `json:"id"`
	Paths  []string `json:"paths,omitempty"`
	Ranges []string `json:"ranges,omitempty"`
	Sample string   `json:"sample,omitempty"`
	// State is "free", "yours", "held", "parked", "reserved" (kept for another client) or "broken" (the owner took it
	// from you).
	State       string   `json:"state"`
	Branch      string   `json:"branch,omitempty"`
	Since       string   `json:"since,omitempty"`
	ReservedFor string   `json:"reservedFor,omitempty"`
	Requires    []string `json:"requires,omitempty"`
	// Ready is the branch and commit that unit_submit marked as ready for review.
	Ready *readyView `json:"ready,omitempty"`
}

type readyView struct {
	Branch string `json:"branch"`
	Commit string `json:"commit"`
}

func (c *Capability) list(ctx context.Context, s *gateway.Session, _ json.RawMessage) (string, error) {
	p := s.Project()
	list, err := c.m.Units(ctx, p)
	if err != nil {
		return "", err
	}
	var out []unitView
	lead := false
	branch := claimBranch(s)
	err = c.m.read(ctx, p.Name, func(t *Table) {
		lead = t.IsLead(s.ID())
		for _, u := range list {
			v := unitView{ID: u.ID, Paths: u.Paths, Ranges: u.Ranges, Sample: u.Sample, State: "free", Requires: u.Requires, ReservedFor: t.ReservedFor(u.ID)}
			if r := v.ReservedFor; r != "" && r != s.Client() && r != branch {
				v.State = "reserved"
			}
			if h, ok := t.Holder(u.ID); ok {
				v.State, v.Branch, v.Since = "held", h.Branch, h.Since.UTC().Format("2006-01-02T15:04:05Z")
				switch {
				case h.Session == s.ID():
					v.State = "yours"
				case !h.Parked.IsZero():
					v.State = "parked"
				}
			} else if slices.Contains(t.Broken, Broken{Unit: u.ID, Session: s.ID()}) {
				v.State = "broken"
			}
			if r, ok := t.ReadyOf(u.ID); ok {
				v.Ready = &readyView{Branch: r.Branch, Commit: r.Commit}
			}
			out = append(out, v)
		}
	})
	if err != nil {
		return "", err
	}
	view := map[string]any{"units": out, "maxPerSession": c.cfg.MaxPerSession, "lead": lead}
	if err := c.m.PlanError(p.Name); err != nil {
		view["planError"] = err.Error()
	}
	b, err := json.Marshal(view)
	return string(b), err
}

func unitArg(args json.RawMessage) (string, error) {
	a, err := kit.Args[struct {
		Unit string `json:"unit"`
	}](args)
	switch {
	case err != nil:
		return "", err
	case a.Unit == "":
		return "", errors.New("unit is empty: call list_units for the ids")
	case !units.ValidID(a.Unit):
		return "", errors.New("unit is not a unit id: call list_units for the ids")
	}
	return a.Unit, nil
}

func (c *Capability) claim(ctx context.Context, s *gateway.Session, args json.RawMessage) (string, error) {
	id, err := unitArg(args)
	if err != nil {
		return "", err
	}
	list, err := c.m.Units(ctx, s.Project())
	if err != nil {
		return "", err
	}
	if _, ok := units.Find(list, id); !ok {
		return "", fmt.Errorf("%s is not a unit of this project. %s", id, c.free(ctx, s, list))
	}
	if err := c.take(ctx, s, []string{id}, list); err != nil {
		return "", err
	}
	return "You hold " + id + " until the session ends or you call release_unit.", nil
}

// errEnded refuses a claim to a session that ends. It frees its units once, so a claim after that would stay.
var errEnded = errors.New("the session is ending")

// take claims units for a session, all of them or none, or says why it cannot.
func (c *Capability) take(ctx context.Context, s *gateway.Session, ids []string, list []units.Unit) error {
	var id, branch string
	var holder Claim
	var taken []string
	err := c.m.with(ctx, s.Project().Name, func(t *Table) (bool, error) {
		// The state and the branch can change until the transaction starts. Release and Prepare then find this claim.
		if slices.Contains([]gateway.State{gateway.StateEnding, gateway.StateParked, gateway.StateEnded}, s.State()) {
			return false, errEnded
		}
		branch = claimBranch(s)
		for _, id = range ids {
			if holder, _ = t.Holder(id); holder.Session == s.ID() {
				continue
			}
			claim := Claim{Unit: id, Session: s.ID(), Branch: branch, Client: s.Client(), Since: c.m.Now().UTC()}
			if err := t.Take(claim, c.cfg.MaxPerSession); err != nil {
				return false, err
			}
			taken = append(taken, id)
		}
		return len(taken) > 0, nil
	})
	switch {
	case errors.Is(err, ErrHeld):
		return fmt.Errorf("%s is held by branch %s since %s. %s", id, holder.Branch, holder.Since.UTC().Format("15:04 UTC"), c.free(ctx, s, list))
	case errors.Is(err, ErrBroken):
		return fmt.Errorf("the owner took %s from this session. Work on another unit. %s", id, c.free(ctx, s, list))
	case errors.Is(err, ErrReserved):
		return fmt.Errorf("%s is reserved for another client by the lead. %s", id, c.free(ctx, s, list))
	case errors.Is(err, ErrTooMany):
		return fmt.Errorf("this session would hold more than %d units, the most it may. Call release_unit first", c.cfg.MaxPerSession)
	case err != nil:
		return err
	}
	for _, id := range taken {
		s.Emit(gateway.Event{Type: EventClaimed, Branch: branch, Detail: id})
	}
	return nil
}

// free names the free units, for an error that an agent reads.
func (c *Capability) free(ctx context.Context, s *gateway.Session, list []units.Unit) string {
	var ids []string
	_ = c.m.read(ctx, s.Project().Name, func(t *Table) {
		for _, u := range list {
			if _, ok := t.Holder(u.ID); !ok {
				ids = append(ids, u.ID)
			}
		}
	})
	if len(ids) == 0 {
		return "No unit is free."
	}
	if len(ids) > 10 {
		ids = append(ids[:10], "and more: call list_units")
	}
	return "Free units: " + strings.Join(ids, ", ") + "."
}

func (c *Capability) release(ctx context.Context, s *gateway.Session, args json.RawMessage) (string, error) {
	id, err := unitArg(args)
	if err != nil {
		return "", err
	}
	if !c.holds(ctx, s, id) {
		return "", fmt.Errorf("this session does not hold %s", id)
	}
	note, err := c.saveAndPush(ctx, s, id)
	if err != nil {
		return "", err
	}
	err = c.m.with(ctx, s.Project().Name, func(t *Table) (bool, error) {
		if !t.Release(id, s.ID()) {
			return false, fmt.Errorf("%s this session no longer holds %s: the owner took it", note, id)
		}
		return true, nil
	})
	if err != nil {
		return "", err
	}
	s.Emit(gateway.Event{Type: EventReleased, Detail: id})
	return note + " Released " + id + ".", nil
}

// holds reports whether the session holds a unit.
func (c *Capability) holds(ctx context.Context, s *gateway.Session, id string) bool {
	held := false
	_ = c.m.read(ctx, s.Project().Name, func(t *Table) {
		h, ok := t.Holder(id)
		held = ok && h.Session == s.ID()
	})
	return held
}

// saveAndPush saves the session's work before a release. With the relay, it also waits for the relay's report on the
// saved commit. The relay asks for the policy when it pushes, so the claim must last until then: else the gate
// refuses the unit's paths as held by no one.
func (c *Capability) saveAndPush(ctx context.Context, s *gateway.Session, id string) (string, error) {
	note, err := saveAndPush(ctx, s, "WIP: release "+id, c.relay)
	if err != nil {
		return "", fmt.Errorf("%w, so you still hold %s", err, id)
	}
	return note, nil
}

// saveAndPush saves a session's work with a message and, with the relay's book, waits for its push. It gives a note of
// what it did.
func saveAndPush(ctx context.Context, s *gateway.Session, message string, relay *relaycap.Book) (string, error) {
	if _, writable := workspace.Branch(s); !writable {
		return "Nothing to save.", nil
	}
	note := "Nothing to save."
	commit, changed, err := workspace.Save(ctx, s, message)
	if err != nil {
		return "", fmt.Errorf("the save failed: %w", err)
	}
	if changed {
		note = "Saved " + kit.Short(commit) + "."
	}
	if relay != nil {
		if err := relay.WaitPushed(ctx, s); err != nil {
			return "", fmt.Errorf("the push did not finish: %w", err)
		}
		note += " Pushed."
	}
	return note, nil
}

// CheckCall claims the unit that a tool's argument touches, or refuses the call (docs/design.md, section 9.4).
func (c *Capability) CheckCall(ctx context.Context, s *gateway.Session, tool string, args json.RawMessage) error {
	if err := c.checkCall(ctx, s, tool, args); err != nil {
		return err
	}
	if s.LocksEnforced() {
		return c.reconcile(ctx, s)
	}
	return nil
}

// checkCall claims the unit that a call touches, or refuses the call.
func (c *Capability) checkCall(ctx context.Context, s *gateway.Session, tool string, args json.RawMessage) error {
	i := slices.IndexFunc(c.cfg.Claims, func(r gateway.ClaimRule) bool { return r.Tool == tool })
	if i < 0 {
		if c.cfg.ReadOnly == nil || slices.Contains(c.cfg.ReadOnly, tool) {
			return nil
		}
		return c.needsAClaim(ctx, s, tool)
	}
	rule := c.cfg.Claims[i]
	values := Arguments(args, rule.Arg)
	switch {
	case len(values) == 0:
		return nil // the server answers a call without the argument
	case len(values) > maxValues:
		return fmt.Errorf("%s has %d values; the gateway checks at most %d in one call", rule.Arg, len(values), maxValues)
	}
	list, err := c.m.Units(ctx, s.Project())
	if err != nil {
		return err
	}
	var ids []string
	for _, v := range values {
		u, ok, err := unitOf(s, rule.Kind, v, list)
		if err != nil {
			return err
		}
		if ok && !slices.Contains(ids, u.ID) {
			ids = append(ids, u.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return c.take(ctx, s, ids, list)
}

// maxValues is the most values of a claimed argument in one call. Each value is checked against every unit.
const maxValues = 1000

func (c *Capability) needsAClaim(ctx context.Context, s *gateway.Session, tool string) error {
	n := 0
	_ = c.m.read(ctx, s.Project().Name, func(t *Table) { n = len(t.Held(s.ID())) })
	if n > 0 {
		return nil
	}
	return fmt.Errorf("%s may change files, so it needs a unit. Call list_units, then claim_unit", tool)
}

// Arguments reads an argument: a string, a number, or a list of them. A dot in name reaches into an object. A value
// of another type is left out, so the server answers it.
func Arguments(args json.RawMessage, name string) []string {
	d := json.NewDecoder(bytes.NewReader(args))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return nil
	}
	for part := range strings.SplitSeq(name, ".") {
		obj, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = obj[part]
	}
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	var out []string
	for _, x := range list {
		switch x := x.(type) {
		case string:
			if x != "" {
				out = append(out, x)
			}
		case json.Number:
			out = append(out, x.String())
		}
	}
	return out
}

// unitOf finds the unit that a value touches. ok is false when no unit covers it: the call may go on.
func unitOf(s *gateway.Session, kind, value string, list []units.Unit) (units.Unit, bool, error) {
	switch kind {
	case "sample":
		u, ok := units.Find(list, "sample:"+filepath.Base(value))
		return u, ok, nil
	case "unit":
		u, ok := units.Find(list, value)
		if !ok {
			return units.Unit{}, false, fmt.Errorf("%s is not a unit of this project", value)
		}
		return u, true, nil
	case "range":
		a, err := units.ParseAddr(value)
		if err != nil {
			return units.Unit{}, false, err
		}
		u, ok := units.RangeOwner(list, a)
		return u, ok, nil
	}
	rel, err := inWorkspace(s.Workdir(), value)
	if err != nil {
		return units.Unit{}, false, err
	}
	u, ok := units.Owner(list, rel)
	return u, ok, nil
}

// inWorkspace gives a path argument relative to the work tree. The server follows symbolic links, so the path is
// read as the server reads it: a link in the work tree cannot lead the path into another unit or out of the tree. A
// server may drop "name/.." from a path before it opens it, or may leave that to the kernel. When name is a link, the
// two are not the same file, so such a path is refused.
func inWorkspace(work, value string) (string, error) {
	t := tree{names: [][]string{pathParts(work)}}
	base, err := filepath.EvalSymlinks(work)
	if err == nil {
		t.names = append(t.names, pathParts(base))
		t.dir, err = os.OpenRoot(base)
	}
	switch {
	case err == nil:
		defer func() { _ = t.dir.Close() }()
	case !errors.Is(err, fs.ErrNotExist): // The first call of a session comes before its work tree.
		return "", err
	}
	followed, err := t.follow(value)
	if errors.Is(err, errOutside) {
		return "", fmt.Errorf("%s is %w", value, err)
	}
	if err != nil {
		return "", err
	}
	if cleaned, err := t.follow(filepath.Clean(value)); err != nil || cleaned != followed {
		return "", errors.Join(fmt.Errorf("%s goes back over a link with ../, so give the path without it", value), err)
	}
	return filepath.ToSlash(followed), nil
}

// maxLinks is the most symbolic links in one path, as in the kernel.
const maxLinks = 40

var errOutside = errors.New("outside the workspace")

// tree is a work tree. dir is nil when the tree is not there yet, so it has no links. names are the parts of its absolute paths: as the config gives it, and without links.
type tree struct {
	dir   *os.Root
	names [][]string
}

// pathParts splits a path, without its empty and "." parts.
func pathParts(p string) []string {
	return slices.DeleteFunc(strings.Split(p, "/"), func(part string) bool { return part == "" || part == "." })
}

// enter gives the parts of an absolute path under the work tree.
func (t tree) enter(p string) ([]string, error) {
	parts := pathParts(p)
	for _, name := range t.names {
		if len(parts) >= len(name) && slices.Equal(parts[:len(name)], name) {
			return parts[len(name):], nil
		}
	}
	return nil, errOutside
}

// follow follows the symbolic links of a path as the kernel does when it makes a file there. So it also follows a
// link to a file that does not exist yet: a write through that link makes the file. A part that does not exist is no
// link. A part that the gateway cannot read is an error: it could be one. It reads nothing outside the work tree: a
// path that leaves the tree is refused there, even if it comes back.
func (t tree) follow(p string) (string, error) {
	resolved, links := ".", 0
	var rest []string
	for next := p; ; links++ {
		if links > maxLinks {
			return "", fmt.Errorf("%s has more than %d links", p, maxLinks)
		}
		parts := pathParts(next)
		if filepath.IsAbs(next) {
			var err error
			if parts, err = t.enter(next); err != nil {
				return "", err
			}
			resolved = "."
		}
		var err error
		if resolved, next, rest, err = t.walk(resolved, append(parts, rest...)); err != nil || next == "" {
			return resolved, err
		}
	}
}

// walk goes down the parts from a folder of the tree to the first link. It gives the place that it reached, the
// link's target, or "" when there was no link, and the parts after the link.
func (t tree) walk(at string, parts []string) (reached, target string, rest []string, err error) {
	for i, part := range parts {
		if part == ".." {
			if at == "." {
				return "", "", nil, errOutside
			}
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, part)
		target, err := "", fs.ErrNotExist
		if t.dir != nil {
			target, err = t.dir.Readlink(next)
		}
		switch {
		case err == nil:
			return at, target, parts[i+1:], nil
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENOTDIR):
			at = next
		default:
			return "", "", nil, err
		}
	}
	return at, "", nil, nil
}

// claimBranch gives the branch that the session's claims cover: the branch that it writes, or "" when it writes none.
// The gate gives a unit's paths to the branch of its claim, so a session that only reads a branch must not give
// that branch the units that it claims.
func claimBranch(s *gateway.Session) string {
	if branch, writable := workspace.Branch(s); writable {
		return branch
	}
	return ""
}

// Prepare writes the session's branch into its claims: a claim made before the session bound has none. It refuses a
// branch that the claims of another session cover, such as the branch of a parked session: the gate would give the
// new session that session's units.
func (c *Capability) Prepare(ctx context.Context, s *gateway.Session) error {
	branch := claimBranch(s)
	return c.m.with(ctx, s.Project().Name, func(t *Table) (bool, error) {
		if cl, ok := find(t.Claims, func(cl Claim) bool { return branch != "" && cl.Branch == branch && cl.Session != s.ID() }); ok {
			return false, fmt.Errorf("branch %s holds the unsaved claim of another session on %s. Start a new session on another branch",
				branch, cl.Unit)
		}
		return t.SetBranch(s.ID(), branch), nil
	})
}

// Release frees the session's units. A parked session keeps them for ParkedFor, so no one else changes its
// files before its work is pushed.
func (c *Capability) Release(s *gateway.Session) {
	c.servers.Delete(s.ID())
	ctx := s.Context()
	parked := s.Parked()
	err := c.m.with(ctx, s.Project().Name, func(t *Table) (bool, error) {
		if parked {
			return t.Park(s.ID(), c.m.Now().UTC()), nil
		}
		return t.Forget(s.ID()), nil
	})
	if err != nil {
		s.Log().Error("cannot release the units", "error", err.Error())
	}
}

// Policy denies the paths of the units that the branch does not hold.
func (c *Capability) Policy(ctx context.Context, p gateway.Project, branch string, pol *gate.Policy) error {
	list, err := c.m.Units(ctx, p)
	if err != nil {
		return err
	}
	return c.m.read(ctx, p.Name, func(t *Table) {
		denied, held := t.Denied(list, branch)
		pol.DeniedPaths, pol.HeldPaths = append(pol.DeniedPaths, denied...), append(pol.HeldPaths, held...)
		if t.Lead == nil || t.Lead.Branch != branch {
			pol.DeniedPaths = append(pol.DeniedPaths, units.PlanFile)
		}
	})
}

// Status gives the session's units.
func (c *Capability) Status(s *gateway.Session) any {
	ctx := s.Context()
	var held []string
	lead := false
	err := c.m.read(ctx, s.Project().Name, func(t *Table) {
		for _, h := range t.Held(s.ID()) {
			held = append(held, h.Unit)
		}
		lead = t.IsLead(s.ID())
	})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"held": held, "maxPerSession": c.cfg.MaxPerSession, "lead": lead}
}
