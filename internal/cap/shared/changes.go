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

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the change requests: a session asks the owner of a shared unit for a change, and the owner resolves it.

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
