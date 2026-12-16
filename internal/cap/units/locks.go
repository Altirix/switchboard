package units

import (
	"context"
	"fmt"
	"slices"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

// locksKey keeps the paths that a session's server sees read only now.
const locksKey = "units.locks"

// Locked gives the paths of the units that the session does not hold. The runner binds them read only when the
// server starts (docs/design.md, section 9.4, layer 2).
func (c *Capability) Locked(ctx context.Context, s *gateway.Session) []string {
	want, err := c.wantLocked(ctx, s)
	if err != nil {
		s.Log().Error("units: cannot list the units to lock", "error", err.Error())
	}
	s.SetValue(locksKey, want)
	return want
}

// wantLocked gives the paths of the units that the session does not hold, less the paths of the units that it does.
func (c *Capability) wantLocked(ctx context.Context, s *gateway.Session) ([]string, error) {
	list, err := c.m.Units(ctx, s.Project())
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	err = c.m.read(s.Project().Name, func(t *Table) {
		for _, h := range t.Held(s.ID()) {
			held[h.Unit] = true
		}
	})
	return lockPaths(list, held), err
}

func lockPaths(list []units.Unit, held map[string]bool) []string {
	open := map[string]bool{}
	for _, u := range list {
		if held[u.ID] {
			for _, p := range u.Paths {
				open[p] = true
			}
		}
	}
	var out []string
	for _, u := range list {
		for _, p := range u.Paths {
			if !held[u.ID] && !open[p] {
				out = append(out, p)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// reconcile brings the server's read-only paths in line with the session's claims, before a call reaches the
// server: a claim on touch opens its unit, and a release or a broken claim locks it. It locks first, so a path is
// never open by mistake.
func (c *Capability) reconcile(ctx context.Context, s *gateway.Session) error {
	want, err := c.wantLocked(ctx, s)
	if err != nil {
		return err
	}
	have, _ := s.Value(locksKey).([]string)
	lock := diff(want, have)
	unlock := diff(have, want)
	if len(lock) == 0 && len(unlock) == 0 {
		return nil
	}
	if err := s.SetWritable(ctx, lock, false); err != nil {
		return fmt.Errorf("the runner could not lock the units that this session does not hold: %w", err)
	}
	if err := s.SetWritable(ctx, unlock, true); err != nil {
		s.SetValue(locksKey, append(diff(have, unlock), lock...))
		return fmt.Errorf("the runner could not open the units that this session holds: %w", err)
	}
	s.SetValue(locksKey, want)
	return nil
}

// diff gives the items of a that are not in b.
func diff(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}
