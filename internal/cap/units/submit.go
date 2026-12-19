package units

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

// EventSubmitted says that a unit is ready for review. Its detail is the unit.
const EventSubmitted = "unit_submitted"

// maxCheckText is how much of a failed check's text unit_submit gives back.
const maxCheckText = 4000

// submit runs the checks of a unit, saves and pushes, and marks the unit as ready (docs/design.md, section 9.3).
func (c *Capability) submit(ctx context.Context, s *gateway.Session, args json.RawMessage) (string, error) {
	id, err := unitArg(args)
	if err != nil {
		return "", err
	}
	p := s.Project()
	list, err := c.m.Units(ctx, p)
	if err != nil {
		return "", err
	}
	u, ok := units.Find(list, id)
	if !ok {
		return "", fmt.Errorf("%s is not a unit of this project. Call list_units for the ids", id)
	}
	if !c.holds(ctx, s, id) {
		return "", fmt.Errorf("this session does not hold %s: claim it first", id)
	}
	if err := c.check(ctx, s, u); err != nil {
		return "", fmt.Errorf("%s is not ready: %w", id, err)
	}
	note, err := c.saveAndPush(ctx, s, id)
	if err != nil {
		return "", err
	}
	branch, commit, _, ok := workspace.Published(s)
	if !ok {
		return "", fmt.Errorf("%s is not ready: this session has saved no work", id)
	}
	err = c.m.with(ctx, p.Name, func(t *Table) (bool, error) {
		if h, ok := t.Holder(id); !ok || h.Session != s.ID() {
			return false, fmt.Errorf("%s is not ready: this session no longer holds it", id)
		}
		t.Submit(Ready{Unit: id, Session: s.ID(), Client: s.Client(), Branch: branch, Commit: commit, At: c.m.Now().UTC()})
		return true, nil
	})
	if err != nil {
		return "", err
	}
	s.Emit(gateway.Event{Type: EventSubmitted, Branch: branch, Commit: commit, Detail: id})
	return fmt.Sprintf("%s %s is ready for review on branch %s at %s. A new save on the branch clears the mark: submit again after it.", note, id, branch, kit.Short(commit)), nil
}

// check runs the checks of the other capabilities, then the server's tools of units.submit.checks.
func (c *Capability) check(ctx context.Context, s *gateway.Session, u units.Unit) error {
	for _, f := range c.m.submitChecks(s.Project().Kind) {
		if err := f(ctx, s, u); err != nil {
			return err
		}
	}
	if c.cfg.Submit == nil {
		return nil
	}
	var failed []string
	for _, chk := range c.cfg.Submit.Checks {
		text, isErr, err := s.CallServer(ctx, chk.Tool, expand(chk.Arguments, u))
		switch {
		case err != nil:
			failed = append(failed, err.Error())
		case isErr:
			failed = append(failed, chk.Tool+" failed: "+kit.Clip(text, maxCheckText))
		}
	}
	if len(failed) > 0 {
		return errors.New("fix these and submit again:\n" + strings.Join(failed, "\n"))
	}
	return nil
}

// expand puts the unit's id and first path into the string values of a check's arguments.
func expand(args json.RawMessage, u units.Unit) json.RawMessage {
	path := ""
	if len(u.Paths) > 0 {
		path = u.Paths[0]
	}
	return Expand(args, "{unit}", u.ID, "{path}", path)
}

// Expand puts values into the string values of arguments: pairs are a template, then its value. The values go in
// as JSON string content, so a quote in a value cannot change the arguments' shape.
func Expand(args json.RawMessage, pairs ...string) json.RawMessage {
	if len(args) == 0 {
		return json.RawMessage(`{}`)
	}
	quoted := slices.Clone(pairs)
	for i := 1; i < len(quoted); i += 2 {
		b, _ := json.Marshal(quoted[i])
		quoted[i] = string(b[1 : len(b)-1])
	}
	return json.RawMessage(strings.NewReplacer(quoted...).Replace(string(args)))
}

// Observe drops the ready marks of a branch that has new work.
func (c *Capability) Observe(s *gateway.Session, e gateway.Event) {
	ctx := s.Context()
	if e.Type != gateway.EventBranchUpdated || e.Branch == "" {
		return
	}
	var dropped []string
	err := c.m.with(ctx, s.Project().Name, func(t *Table) (bool, error) {
		dropped = t.Moved(e.Branch, e.Commit)
		return len(dropped) > 0, nil
	})
	if err != nil {
		s.Log().Error("units: cannot clear the ready marks", "error", err.Error())
		return
	}
	if len(dropped) > 0 {
		s.Notify(strings.Join(dropped, ", ") + " changed after unit_submit, so it is no longer ready for review. Call unit_submit again when it is done.")
	}
}
