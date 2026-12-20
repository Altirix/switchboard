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

// Lead is the project's lead session (docs/design.md, section 9.6). The owner names it in the portal.
type Lead struct {
	Session string `json:"session"`
	// Branch is the lead's branch. It is empty until the session binds.
	Branch string `json:"branch,omitempty"`
}

// Reservation keeps a unit for one client name or branch (docs/design.md, section 9.6).
type Reservation struct {
	Unit string `json:"unit"`
	For  string `json:"for"`
}

// Table is the claims of one project.
type Table struct {
	Claims   []Claim       `json:"claims"`
	Broken   []Broken      `json:"broken,omitempty"`
	Lead     *Lead         `json:"lead,omitempty"`
	Reserved []Reservation `json:"reserved,omitempty"`
	Ready    []Ready       `json:"ready,omitempty"`
}

// Ready says that a unit is ready for review on a branch at a commit (docs/design.md, section 9.6). unit_submit
// sets it. A later save on the branch, a new submit or the owner clears it.
type Ready struct {
	Unit    string    `json:"unit"`
	Session string    `json:"session"`
	Client  string    `json:"client,omitempty"`
	Branch  string    `json:"branch"`
	Commit  string    `json:"commit"`
	At      time.Time `json:"at"`
}

// Submit marks a unit as ready, in place of an older mark of the unit.
func (t *Table) Submit(r Ready) {
	t.Unready(r.Unit)
	t.Ready = append(t.Ready, r)
}

// Unready drops the ready mark of a unit. It reports whether there was one.
func (t *Table) Unready(unit string) bool {
	n := len(t.Ready)
	t.Ready = slices.DeleteFunc(t.Ready, func(r Ready) bool { return r.Unit == unit })
	return len(t.Ready) < n
}

// Moved drops the ready marks of branch whose commit is not commit: the branch has new work. It gives the units
// whose marks it dropped.
func (t *Table) Moved(branch, commit string) []string {
	var units []string
	t.Ready = slices.DeleteFunc(t.Ready, func(r Ready) bool {
		drop := r.Branch == branch && r.Commit != commit
		if drop {
			units = append(units, r.Unit)
		}
		return drop
	})
	return units
}

// ReadyOf gives the ready mark of a unit.
func (t *Table) ReadyOf(unit string) (Ready, bool) {
	return find(t.Ready, func(r Ready) bool { return r.Unit == unit })
}

// find gives the first item of list that match accepts.
func find[T any](list []T, match func(T) bool) (T, bool) {
	if i := slices.IndexFunc(list, match); i >= 0 {
		return list[i], true
	}
	var zero T
	return zero, false
}

// Errors of Take.
var (
	ErrHeld     = errors.New("the unit is held")
	ErrTooMany  = errors.New("the session holds its limit of units")
	ErrBroken   = errors.New("the owner broke this session's claim on the unit")
	ErrReserved = errors.New("the unit is reserved for another client")
)

// IsLead reports whether session is the project's lead.
func (t *Table) IsLead(session string) bool { return t.Lead != nil && t.Lead.Session == session }

// ReservedFor gives whom a unit is kept for, or "".
func (t *Table) ReservedFor(unit string) string {
	r, _ := find(t.Reserved, func(r Reservation) bool { return r.Unit == unit })
	return r.For
}

// Reserve keeps a unit for a client name or branch. An empty for drops the reservation. It reports whether the table
// changed.
func (t *Table) Reserve(unit, forWhom string) bool {
	old := t.ReservedFor(unit)
	if old == forWhom {
		return false
	}
	t.Reserved = slices.DeleteFunc(t.Reserved, func(r Reservation) bool { return r.Unit == unit })
	if forWhom != "" {
		t.Reserved = append(t.Reserved, Reservation{Unit: unit, For: forWhom})
	}
	return true
}

// Holder gives the claim on a unit.
func (t *Table) Holder(unit string) (Claim, bool) {
	return find(t.Claims, func(c Claim) bool { return c.Unit == unit })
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
	if r := t.ReservedFor(c.Unit); r != "" && r != c.Client && r != c.Branch && !t.IsLead(c.Session) {
		return ErrReserved
	}
	if len(t.Held(c.Session)) >= maxUnits && !t.IsLead(c.Session) {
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
	lead := t.IsLead(session)
	if lead {
		t.Lead = nil
	}
	return len(t.Claims) < n || len(t.Broken) < b || lead
}

// Park marks the claims of a session as parked at now. A parked session is no longer the lead. It reports whether
// the table changed.
func (t *Table) Park(session string, now time.Time) bool {
	changed := t.IsLead(session)
	if changed {
		t.Lead = nil
	}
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
	if t.IsLead(session) && t.Lead.Branch != branch {
		t.Lead.Branch, changed = branch, true
	}
	for i := range t.Claims {
		if t.Claims[i].Session == session && t.Claims[i].Branch != branch {
			t.Claims[i].Branch = branch
			changed = true
		}
	}
	return changed
}

// Denied gives the paths of every unit that branch does not hold, and the paths of the units that it holds, for the
// gate. An entry that a unit of the branch has too is not denied. The gate decides a path by its longest entry, as
// units.Owner does.
func (t *Table) Denied(list []units.Unit, branch string) (denied, held []string) {
	var mine, others, out []string
	for _, u := range list {
		if h, ok := t.Holder(u.ID); ok && h.Branch == branch {
			mine = append(mine, u.Paths...)
		} else {
			others = append(others, u.Paths...)
		}
	}
	for _, p := range others {
		if !slices.Contains(mine, p) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	slices.Sort(mine)
	return out, slices.Compact(mine)
}
