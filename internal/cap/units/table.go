package units

import (
	"errors"
	"slices"
	"time"

	"github.com/Altirix/switchboard/internal/units"
)

// ParkedFor is how long a parked session keeps its claims (docs/design.md, section 9.4).
const ParkedFor = 24 * time.Hour

// Claim is the record that a session holds a unit.
type Claim struct {
	Unit    string `json:"unit"`
	Session string `json:"session"`
	// Branch is the session's branch. It is empty until the session binds.
	Branch string    `json:"branch,omitempty"`
	Client string    `json:"client,omitempty"`
	Since  time.Time `json:"since"`
	// Parked is when the holder ended without its push. The claim then lasts ParkedFor.
	Parked time.Time `json:"parked,omitzero"`
}

// Broken is a claim that the owner broke. The session may not take the unit again.
type Broken struct {
	Unit    string `json:"unit"`
	Session string `json:"session"`
}

// Table is the claims of one project.
type Table struct {
	Claims []Claim  `json:"claims"`
	Broken []Broken `json:"broken,omitempty"`
}

// Errors of Take.
var (
	ErrHeld    = errors.New("the unit is held")
	ErrTooMany = errors.New("the session holds its limit of units")
	ErrBroken  = errors.New("the owner broke this session's claim on the unit")
)

// Holder gives the claim on a unit.
func (t *Table) Holder(unit string) (Claim, bool) {
	i := slices.IndexFunc(t.Claims, func(c Claim) bool { return c.Unit == unit })
	if i < 0 {
		return Claim{}, false
	}
	return t.Claims[i], true
}

// Held gives the claims of a session.
func (t *Table) Held(session string) []Claim {
	var out []Claim
	for _, c := range t.Claims {
		if c.Session == session {
			out = append(out, c)
		}
	}
	return out
}

// Take gives c.Unit to c.Session. It changes nothing when the session holds the unit. max is the most units that one
// session may hold.
func (t *Table) Take(c Claim, maxUnits int) error {
	if h, ok := t.Holder(c.Unit); ok {
		if h.Session == c.Session {
			return nil
		}
		return ErrHeld
	}
	if slices.Contains(t.Broken, Broken{Unit: c.Unit, Session: c.Session}) {
		return ErrBroken
	}
	if len(t.Held(c.Session)) >= maxUnits {
		return ErrTooMany
	}
	t.Claims = append(t.Claims, c)
	return nil
}

// Release frees a unit that a session holds. It reports whether the session held it.
func (t *Table) Release(unit, session string) bool {
	n := len(t.Claims)
	t.Claims = slices.DeleteFunc(t.Claims, func(c Claim) bool { return c.Unit == unit && c.Session == session })
	return len(t.Claims) < n
}

// Forget frees every unit of a session and drops its broken marks. It reports whether the table changed.
func (t *Table) Forget(session string) bool {
	n, b := len(t.Claims), len(t.Broken)
	t.Claims = slices.DeleteFunc(t.Claims, func(c Claim) bool { return c.Session == session })
	t.Broken = slices.DeleteFunc(t.Broken, func(x Broken) bool { return x.Session == session })
	return len(t.Claims) < n || len(t.Broken) < b
}

// Park marks the claims of a session as parked at now. It reports whether the table changed.
func (t *Table) Park(session string, now time.Time) bool {
	changed := false
	for i := range t.Claims {
		if t.Claims[i].Session == session && t.Claims[i].Parked.IsZero() {
			t.Claims[i].Parked = now
			changed = true
		}
	}
	return changed
}

// Break frees a unit and keeps its holder from taking it again.
func (t *Table) Break(unit string) (Claim, bool) {
	c, ok := t.Holder(unit)
	if !ok {
		return Claim{}, false
	}
	t.Release(unit, c.Session)
	if c.Parked.IsZero() {
		t.Broken = append(t.Broken, Broken{Unit: unit, Session: c.Session})
	}
	return c, true
}

// Expire drops parked claims older than ParkedFor. It reports whether the table changed.
func (t *Table) Expire(now time.Time) bool {
	n := len(t.Claims)
	t.Claims = slices.DeleteFunc(t.Claims, func(c Claim) bool { return !c.Parked.IsZero() && now.Sub(c.Parked) >= ParkedFor })
	return len(t.Claims) < n
}

// SetBranch sets the branch of a session's claims. It reports whether the table changed.
func (t *Table) SetBranch(session, branch string) bool {
	changed := false
	for i := range t.Claims {
		if t.Claims[i].Session == session && t.Claims[i].Branch != branch {
			t.Claims[i].Branch = branch
			changed = true
		}
	}
	return changed
}

// Denied gives the paths of every unit that branch does not hold, for the gate. A path that a unit of the branch
// covers is not denied, even when another unit covers it too.
func (t *Table) Denied(list []units.Unit, branch string) []string {
	var mine []string
	for _, u := range list {
		if h, ok := t.Holder(u.ID); ok && h.Branch == branch {
			mine = append(mine, u.Paths...)
		}
	}
	var out []string
	for _, u := range list {
		if h, ok := t.Holder(u.ID); ok && h.Branch == branch {
			continue
		}
		for _, p := range u.Paths {
			if !slices.Contains(mine, p) && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}
