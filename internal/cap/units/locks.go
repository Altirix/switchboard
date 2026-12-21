package units

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

// server is the binds that a session's server sees now. mu makes one change at a time: two calls of a session can run
// at once, and a server can start meanwhile.
type server struct {
	mu   sync.Mutex
	have binds
}

// Locked gives the paths of the units that the session does not hold. The runner binds them read only when the
// server starts (docs/design.md, section 9.4, layer 2). A unit that the session holds inside one of them opens at
// the first call.
func (c *Capability) Locked(ctx context.Context, s *gateway.Session) []string {
	v, _ := c.servers.LoadOrStore(s.ID(), &server{})
	srv, _ := v.(*server)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	want, err := c.wantBinds(ctx, s)
	if err != nil {
		s.Log().Error("units: cannot list the units to lock", "error", err.Error())
	}
	srv.have = binds{}
	for p, w := range want {
		if !w {
			srv.have[p] = false
		}
	}
	return slices.Sorted(maps.Keys(srv.have))
}

// wantBinds gives the binds that the session's claims ask for.
func (c *Capability) wantBinds(ctx context.Context, s *gateway.Session) (binds, error) {
	list, err := c.m.Units(ctx, s.Project())
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	err = c.m.read(ctx, s.Project().Name, func(t *Table) {
		for _, h := range t.Held(s.ID()) {
			held[h.Unit] = true
		}
	})
	return lockBinds(list, held), err
}

// binds maps a path of the work tree to whether the server may write it. The longest entry that covers a path
// decides, as units.Owner does. A path that no entry covers is writable.
type binds map[string]bool

func (b binds) writable(path string) bool {
	best, w := -1, true
	for e, ew := range b {
		if len(e) > best && gate.Covered([]string{e}, path) {
			best, w = len(e), ew
		}
	}
	return w
}

// lockBinds gives the binds of a session: each path of a unit that it does not hold is read only, less the paths of
// the units that it holds. A path of a held unit inside a read-only path is writable.
func lockBinds(list []units.Unit, held map[string]bool) binds {
	open := map[string]bool{}
	for _, u := range list {
		if held[u.ID] {
			for _, p := range u.Paths {
				open[p] = true
			}
		}
	}
	out := binds{}
	for _, u := range list {
		for _, p := range u.Paths {
			if !held[u.ID] && !open[p] {
				out[p] = false
			}
		}
	}
	for p := range open {
		if !out.writable(p) {
			out[p] = true
		}
	}
	return out
}

// bind sets the mode of a path. The new bind hides the binds below it.
func (b binds) bind(p string, writable bool) {
	for q := range b {
		if gate.Covered([]string{p}, q) {
			delete(b, q)
		}
	}
	b[p] = writable
}

// step is one bind of a plan.
type step struct {
	path     string
	writable bool
}

// plan gives the binds that take a server from have to want. It binds the shorter paths first, because a bind of a
// folder hides the binds below it.
func plan(have, want binds) []step {
	have = maps.Clone(have)
	keys := slices.Collect(maps.Keys(want))
	for p := range have {
		if _, ok := want[p]; !ok {
			keys = append(keys, p)
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b)) })
	var out []step
	for _, p := range keys {
		if w := want.writable(p); w != have.writable(p) {
			out = append(out, step{p, w})
			have.bind(p, w)
		}
	}
	return out
}

// reconcile brings the server's binds in line with the session's claims, before a call reaches the server: a claim
// on touch opens its unit, and a release or a broken claim locks it. Without a running server it does nothing: the
// binds of the next one come from Locked.
func (c *Capability) reconcile(ctx context.Context, s *gateway.Session) error {
	v, _ := c.servers.Load(s.ID())
	srv, ok := v.(*server)
	if !ok {
		return nil
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if s.State() != gateway.StateBound {
		return nil // SetWritable would do nothing, so the binds stay as Locked gave them.
	}
	want, err := c.wantBinds(ctx, s)
	if err != nil {
		return err
	}
	for _, st := range plan(srv.have, want) {
		if err := s.SetWritable(ctx, []string{st.path}, st.writable); err != nil {
			return fmt.Errorf("the runner could not bind %s to the claims of this session: %w", st.path, err)
		}
		srv.have.bind(st.path, st.writable)
	}
	return nil
}
