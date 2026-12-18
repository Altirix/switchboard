package units

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

// planArgs are the arguments of plan_units.
type planArgs struct {
	Action   string   `json:"action"`
	Unit     string   `json:"unit"`
	Paths    []string `json:"paths"`
	Ranges   []string `json:"ranges"`
	Sample   string   `json:"sample"`
	Requires []string `json:"requires"`
	To       string   `json:"to"`
}

// errNotLead refuses plan_units to a session that is not the lead.
var errNotLead = errors.New("only the lead may change the plan. The owner names the lead in the portal")

// plan runs plan_units (docs/design.md, section 9.6).
func (c *Capability) plan(ctx context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	var a planArgs
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		return "", fmt.Errorf("arguments: %w", err)
	}
	lead := false
	if err := c.m.read(s.Project().Name, func(t *Table) { lead = t.IsLead(s.ID()) }); err != nil {
		return "", err
	}
	if !lead {
		return "", errNotLead
	}
	list, err := c.m.Units(ctx, s.Project())
	if err != nil {
		return "", err
	}
	if a.Action == "assign" {
		return c.assign(s, list, a)
	}
	if _, writable := workspace.Branch(s); !writable {
		return "", workspace.ErrNoClone
	}
	return c.edit(s, list, a)
}

// assign keeps a unit for a client name or branch, at once.
func (c *Capability) assign(s *gateway.Session, list []units.Unit, a planArgs) (string, error) {
	if _, ok := units.Find(list, a.Unit); !ok {
		return "", fmt.Errorf("%s is not a unit of this project", a.Unit)
	}
	if len(a.To) > 200 {
		return "", errors.New("to must be at most 200 characters")
	}
	if err := c.m.with(s.Project().Name, func(t *Table) (bool, error) { return t.Reserve(a.Unit, a.To), nil }); err != nil {
		return "", err
	}
	if a.To == "" {
		return a.Unit + " is not reserved now.", nil
	}
	return fmt.Sprintf("%s is reserved for %s. Only that client or branch, or the lead, may claim it.", a.Unit, a.To), nil
}

// edit changes the plan file in the lead's work tree.
func (c *Capability) edit(s *gateway.Session, list []units.Unit, a planArgs) (string, error) {
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return "", err
	}
	defer root.Close()
	var p units.Plan
	switch b, err := workspace.ReadFile(root, units.PlanFile, maxPlanBytes); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", err
	default:
		if p, err = units.ParsePlan(b); err != nil {
			return "", fmt.Errorf("fix or remove the plan in your workspace first: %w", err)
		}
	}
	i := slices.IndexFunc(p.Units, func(u units.Unit) bool { return u.ID == a.Unit })
	switch a.Action {
	case "create":
		u := units.Unit{ID: a.Unit, Paths: a.Paths, Ranges: a.Ranges, Sample: a.Sample, Requires: a.Requires}
		if i < 0 {
			p.Units = append(p.Units, u)
		} else {
			p.Units[i] = u
		}
	case "remove":
		if i < 0 {
			return "", fmt.Errorf("%s is not in the plan. A unit that the kind's rules find cannot be removed", a.Unit)
		}
		p.Units = slices.Delete(p.Units, i, i+1)
	case "set_requires":
		if i < 0 {
			u, ok := units.Find(list, a.Unit)
			if !ok || u.Sample != "" {
				return "", fmt.Errorf("%s is not a unit that the plan can hold", a.Unit)
			}
			p.Units, i = append(p.Units, u), len(p.Units)
		}
		p.Units[i].Requires = a.Requires
	default:
		return "", fmt.Errorf("action %q: use create, remove, set_requires or assign", a.Action)
	}
	if err := p.Check(); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	if err := root.MkdirAll(path.Dir(units.PlanFile), 0o770); err != nil {
		return "", err
	}
	if err := workspace.WriteFile(root, units.PlanFile, append(b, '\n'), 0o660); err != nil {
		return "", err
	}
	return fmt.Sprintf("Wrote %s with %d units. Save, then merge your branch into %s: the units change then.",
		units.PlanFile, len(p.Units), s.Project().BaseBranch), nil
}
