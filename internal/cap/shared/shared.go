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
	"slices"
	"strings"
	"time"

	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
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
	case !units.ValidID(id):
		return u, errors.New("that is not a unit id: call list_units")
	case !ok:
		return u, fmt.Errorf("%s is not a unit of this project: call list_units", id)
	case !c.cfg.IsShared(id):
		return u, fmt.Errorf("%s is not a shared unit. Claim it to change it", id)
	}
	return u, nil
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
