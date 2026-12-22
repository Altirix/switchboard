package shared

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	unitscap "github.com/Altirix/switchboard/internal/cap/units"

	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/state"
)

// This file is the change requests: a session asks the owner of a shared unit for a change, and the owner resolves it.

func (c *Capability) request(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := kit.Args[requestArgs](raw)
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
	err = c.store.with(ctx, s.Project().Name, func(st *State) (bool, error) {
		if err := st.roomFor(s.ID()); err != nil {
			return false, err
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
	if held && s.NotifySession(h.Session, fmt.Sprintf("change %s asks for a change to %s, which you hold: %q. Call list_changes, then resolve_change.", ch.ID, a.Target, kit.Clip(a.Text, maxNotice))) {
		return fmt.Sprintf("Change %s is open. The holder of %s has a notice.", ch.ID, a.Target), nil
	}
	return fmt.Sprintf("Change %s is open. No live session holds %s: its next holder sees the request.", ch.ID, a.Target), nil
}

// roomFor refuses one more open request of a session when the project, or the session, has the most it may.
func (st *State) roomFor(session string) error {
	open, own := 0, 0
	for _, ch := range st.Changes {
		if ch.Status == StatusOpen {
			open++
			if ch.From == session {
				own++
			}
		}
	}
	switch {
	case open >= maxOpen:
		return fmt.Errorf("the project has %d open change requests, the most it may", maxOpen)
	case own >= maxOpenOf:
		return fmt.Errorf("this session has %d open change requests, the most it may", maxOpenOf)
	}
	return nil
}

func (c *Capability) list(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := kit.Args[listArgs](raw)
	if err != nil {
		return "", err
	}
	var out []Change
	err = c.store.read(ctx, s.Project().Name, func(st *State) {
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
		st, err := c.records.State(ctx, s.Project().Name)
		if err != nil {
			return "", err
		}
		view["recordConflicts"] = st.Conflicts
	}
	b, err := json.Marshal(view)
	return string(b), err
}

func (c *Capability) resolve(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	a, err := kit.Args[resolveArgs](raw)
	if err != nil {
		return "", err
	}
	if err := checkResolve(a.Status, a.Note); err != nil {
		return "", err
	}
	may := func(ch Change, t *unitscap.Table) error {
		if h, ok := t.Holder(ch.Target); (!ok || h.Session != s.ID() || !h.Parked.IsZero()) && !t.IsLead(s.ID()) {
			return fmt.Errorf("only the holder of %s or the lead may resolve change %s", ch.Target, ch.ID)
		}
		return nil
	}
	ch, err := resolveIn(ctx, c.store, s.Project().Name, a.ID, a.Status, a.Note, s.ID(), c.Now().UTC(), may)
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

// resolveIn resolves an open change of a project, when may allows it. may reads the claim table in the same
// transaction, so a session that lets the unit go meanwhile cannot resolve.
func resolveIn(ctx context.Context, st *store, project, id, status, note, by string, now time.Time,
	may func(Change, *unitscap.Table) error,
) (Change, error) {
	var ch Change
	err := st.withClaims(ctx, project, func(state *State, t *unitscap.Table) (bool, error) {
		i := slices.IndexFunc(state.Changes, func(x Change) bool { return x.ID == id })
		if i < 0 {
			return false, fmt.Errorf("%w: there is no change %s: call list_changes", ErrNoChange, id)
		}
		ch = state.Changes[i]
		if ch.Status != StatusOpen {
			return false, fmt.Errorf("change %s is %s already", id, ch.Status)
		}
		if err := may(ch, t); err != nil {
			return false, err
		}
		ch.Status, ch.Note, ch.Resolved, ch.ResolvedBy = status, note, now, by
		state.Changes[i] = ch
		state.dropOldResolved()
		return true, nil
	})
	return ch, err
}

// dropOldResolved keeps the last maxResolved resolved requests, and every open one. Each check of the policy reads the
// whole state, so it must not grow for ever.
func (st *State) dropOldResolved() {
	resolved := slices.DeleteFunc(slices.Clone(st.Changes), func(ch Change) bool { return ch.Status == StatusOpen })
	slices.SortStableFunc(resolved, func(a, b Change) int { return a.Resolved.Compare(b.Resolved) })
	old := resolved[:max(0, len(resolved)-maxResolved)]
	st.Changes = slices.DeleteFunc(st.Changes, func(ch Change) bool {
		return slices.ContainsFunc(old, func(o Change) bool { return o.ID == ch.ID })
	})
}

// ErrNoChange says that a project has no change with the id.
var ErrNoChange = errors.New("no such change")

// ResolvedNotice is the notice that the session that asked for a change gets when the change is resolved.
func ResolvedNotice(ch Change) string {
	note := fmt.Sprintf("your change %s to %s is %s.", ch.ID, ch.Target, ch.Status)
	if ch.Note != "" {
		note += fmt.Sprintf(" Note: %q.", kit.Clip(ch.Note, maxNotice))
	}
	return note
}

// Book is the shared state of every project of a gateway. Main makes one, for every kind and the portal. The portal
// reads and resolves the change requests here: the owner may resolve any of them.
type Book struct {
	store *store
	// Now is the clock. Tests change it.
	Now func() time.Time
}

// NewBook makes the Book of a gateway config, its store and its units manager.
func NewBook(cfg *gateway.Config, st *state.Store, m *unitscap.Manager) *Book {
	return &Book{store: newStore(cfg, st, m), Now: time.Now}
}

// Changes gives a project's change requests, newest first.
func (b *Book) Changes(ctx context.Context, project string) ([]Change, error) {
	var out []Change
	err := b.store.read(ctx, project, func(st *State) {
		out = slices.Clone(st.Changes)
		slices.Reverse(out)
	})
	return out, err
}

// Resolve resolves an open change as the owner.
func (b *Book) Resolve(ctx context.Context, project, id, status, note, by string) (Change, error) {
	if err := checkResolve(status, note); err != nil {
		return Change{}, err
	}
	return resolveIn(ctx, b.store, project, id, status, note, by, b.Now().UTC(), func(Change, *unitscap.Table) error { return nil })
}
