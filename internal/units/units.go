// Package units is the model of work units and claims (docs/design.md, section 9). It is pure: the caller reads the
// files, the samples and the clock, and keeps the claim table.
package units

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/Altirix/switchboard/internal/gate"
)

// Rule makes one unit for each file of the base branch that matches a pattern.
type Rule struct {
	// Match is a pattern of path.Match on the file's path, such as "boards/*/*.kicad_pcb".
	Match string `json:"match"`
	// ID is the unit's id. It may hold {dir}, {name} and {stem} of the matched file, such as "board:{stem}".
	ID string `json:"id"`
	// Paths are what the unit covers, in the form of the gate: "dir/" covers a folder, anything else one file.
	// They may hold the same templates, such as "{dir}/".
	Paths []string `json:"paths"`
}

// SampleRule makes one unit for each sample of the project, with the id "sample:<name>".
type SampleRule struct {
	// Paths are what the unit covers. They may hold {name} and {sha8}, such as "notes/{sha8}/".
	Paths []string `json:"paths,omitempty"`
}

// Unit is a piece of work that one session holds at a time.
type Unit struct {
	ID    string   `json:"id"`
	Paths []string `json:"paths,omitempty"`
	// Ranges are spans of addresses, such as "0x08004000-0x08008000", for a claim rule of kind range.
	Ranges []string `json:"ranges,omitempty"`
	Sample string   `json:"sample,omitempty"`
	// Requires lists the shared units that this unit needs, from the plan (docs/design.md, section 9.6).
	Requires []string `json:"requires,omitempty"`
}

// Sample is what a sample unit needs of a sample.
type Sample struct {
	Name, SHA256 string
}

// ValidID reports whether s may be a unit id: 1 to 200 characters, no space and no control characters.
func ValidID(s string) bool {
	return s != "" && len(s) <= 200 && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// Check reports a rule that cannot work.
func (r Rule) Check() error {
	if _, err := path.Match(r.Match, ""); err != nil || r.Match == "" {
		return fmt.Errorf("unit rule: match %q is not a pattern", r.Match)
	}
	if r.ID == "" {
		return errors.New("unit rule: id is empty")
	}
	if len(r.Paths) == 0 {
		return fmt.Errorf("unit rule %q: paths are empty", r.ID)
	}
	return nil
}

// Discover gives the units of the rules over the files of a tree, sorted by id. When two files give the same id,
// the first rule and the first file win. A unit whose id or paths are not valid after the templates is left out.
func Discover(files []string, rules []Rule) []Unit {
	seen := map[string]bool{}
	var out []Unit
	for _, r := range rules {
		for _, f := range files {
			if ok, _ := path.Match(r.Match, f); !ok {
				continue
			}
			dir, name := path.Dir(f), path.Base(f)
			repl := strings.NewReplacer("{dir}", dir, "{name}", name, "{stem}", strings.TrimSuffix(name, path.Ext(name)))
			if u, ok := expand(repl, r.ID, r.Paths); ok && !seen[u.ID] {
				seen[u.ID] = true
				out = append(out, u)
			}
		}
	}
	slices.SortFunc(out, func(a, b Unit) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// ForSamples gives one unit for each sample, in the order of the samples.
func ForSamples(samples []Sample, r SampleRule) []Unit {
	var out []Unit
	for _, s := range samples {
		repl := strings.NewReplacer("{name}", s.Name, "{sha8}", s.SHA256[:min(8, len(s.SHA256))])
		if u, ok := expand(repl, "sample:"+s.Name, r.Paths); ok {
			u.Sample = s.Name
			out = append(out, u)
		}
	}
	return out
}

func expand(repl *strings.Replacer, id string, paths []string) (Unit, bool) {
	u := Unit{ID: repl.Replace(id)}
	if !ValidID(u.ID) {
		return Unit{}, false
	}
	for _, p := range paths {
		p = repl.Replace(p)
		if !gate.ValidEntry(p) {
			return Unit{}, false
		}
		u.Paths = append(u.Paths, p)
	}
	return u, true
}

// Find gives the unit with an id.
func Find(list []Unit, id string) (Unit, bool) {
	i := slices.IndexFunc(list, func(u Unit) bool { return u.ID == id })
	if i < 0 {
		return Unit{}, false
	}
	return list[i], true
}

// Owner gives the unit that covers a path. When more than one does, the one with the longest entry wins, so a
// sheet unit inside a board folder owns its sheet.
func Owner(list []Unit, p string) (Unit, bool) {
	best, length := Unit{}, -1
	for _, u := range list {
		for _, e := range u.Paths {
			if gate.Covered([]string{e}, p) && len(e) > length {
				best, length = u, len(e)
			}
		}
	}
	return best, length >= 0
}

// PlanFile is the plan of a project's units on its base branch. The lead writes it with plan_units.
const PlanFile = ".sessions/units.json"

// MaxPlanUnits is the most units that a plan holds.
const MaxPlanUnits = 1000

// Plan is the content of PlanFile.
type Plan struct {
	Units []Unit `json:"units"`
}

// ParsePlan reads and checks a plan. A unit of a plan names a sample only when it has ranges, such as a region.
func ParsePlan(b []byte) (Plan, error) {
	var p Plan
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return Plan{}, fmt.Errorf("%s: %w", PlanFile, err)
	}
	return p, p.Check()
}

// Check reports the first unit of the plan that is not valid.
func (p Plan) Check() error {
	if len(p.Units) > MaxPlanUnits {
		return fmt.Errorf("%s: %d units, the most is %d", PlanFile, len(p.Units), MaxPlanUnits)
	}
	seen := map[string]bool{}
	for _, u := range p.Units {
		if err := u.check(); err != nil {
			return fmt.Errorf("%s: %w", PlanFile, err)
		}
		if seen[u.ID] {
			return fmt.Errorf("%s: unit %q is there twice", PlanFile, u.ID)
		}
		seen[u.ID] = true
	}
	return nil
}

func (u Unit) check() error {
	switch {
	case !ValidID(u.ID):
		return fmt.Errorf("unit id %q is not valid", u.ID)
	case u.Sample != "" && len(u.Ranges) == 0:
		return fmt.Errorf("unit %q: a plan cannot make a sample unit. Only a unit with ranges names its sample", u.ID)
	case len(u.Paths) == 0 && len(u.Ranges) == 0:
		return fmt.Errorf("unit %q: paths and ranges are empty", u.ID)
	}
	for _, r := range u.Ranges {
		if _, err := ParseRange(r); err != nil {
			return fmt.Errorf("unit %q: %w", u.ID, err)
		}
	}
	for _, p := range u.Paths {
		if !gate.ValidEntry(p) {
			return fmt.Errorf("unit %q: path %q is not a clean relative path", u.ID, p)
		}
	}
	for _, r := range u.Requires {
		if !ValidID(r) || r == u.ID {
			return fmt.Errorf("unit %q: requires %q is not valid", u.ID, r)
		}
	}
	return nil
}

// Merge gives the discovered units with the plan's units, sorted by id. A plan unit replaces a discovered unit with
// the same id.
func Merge(found []Unit, p Plan) []Unit {
	out := slices.DeleteFunc(slices.Clone(found), func(u Unit) bool {
		return slices.ContainsFunc(p.Units, func(x Unit) bool { return x.ID == u.ID })
	})
	out = append(out, p.Units...)
	slices.SortFunc(out, func(a, b Unit) int { return cmp.Compare(a.ID, b.ID) })
	return out
}
