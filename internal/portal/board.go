package portal

import (
	"context"
	"slices"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the board of the Overview (docs/portal.md, section 6a): a bay for each host, with a jack for each
// session that the host can hold, and a bay for the endpoints.

// boardJacks is the most jacks of a bay. A bay with more says how many it leaves out.
const boardJacks = 24

// jackMarks are the marks of the jacks that need the owner.
var jackMarks = map[string]string{"parked": "!", "broken": "×", "down": "×"}

// jack is a socket of a bay. A free one has no link.
type jack struct {
	Key, Label, Link string
}

// Mark is the mark in the jack, or "".
func (j jack) Mark() string { return jackMarks[j.Key] }

// jackRow is the jacks of a bay, and how many more it has no room for.
type jackRow struct {
	Jacks []jack
	More  int
}

// add puts n of the jack in the row. The number can come from another host, so it makes only the jacks that the row has
// room for. Below one it adds none.
func (r *jackRow) add(j jack, n int) {
	n = max(n, 0)
	shown := min(n, boardJacks-len(r.Jacks))
	r.Jacks = append(r.Jacks, slices.Repeat([]jack{j}, shown)...)
	r.More += n - shown
}

// bay is a host on the board.
type bay struct {
	hostRow
	jackRow
}

// endpointsBay is the endpoints on the board, down first.
type endpointsBay struct {
	jackRow
	Up, Total int
}

// bays gives a bay for each host. A host that never answered has no jacks.
func (p *Portal) bays(hosts []hostRow) []bay {
	out := make([]bay, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, bay{h, p.hostJacks(h)})
	}
	return out
}

// hostJacks gives a jack for each session of a host, parked first, and then its free ones.
func (p *Portal) hostJacks(h hostRow) jackRow {
	var row jackRow
	live := 0
	for _, s := range h.Info.Sessions {
		st := uiState(s.SessionInfo, p.opt.Now())
		if s.State != gateway.StateParked {
			live++
		}
		row.add(jack{st.Key, s.Project + ", " + s.Client + ": " + st.Word, "/" + h.Name + "/sessions/" + s.Session}, 1)
	}
	// An older gateway gives the number of its sessions only.
	row.add(jack{"active", "A live session", "/" + h.Name + "/sessions"}, h.Info.Live-live)
	row.add(jack{}, h.Info.Max-max(live, h.Info.Live))
	return row
}

// endpointsBay gives the bay of the endpoints, or nil when the portal has none to show.
func (p *Portal) endpointsBay(ctx context.Context) *endpointsBay {
	if p.cfg.Endpoints == nil {
		return nil
	}
	list := p.endpoints(ctx).List
	if len(list) == 0 {
		return nil
	}
	b := endpointsBay{Total: len(list)}
	for _, e := range list {
		if e.Up {
			b.Up++
			b.add(jack{"up", e.Target + ": Up", "/endpoints"}, 1)
		} else {
			b.add(jack{"down", e.Target + ": Down", "/endpoints?state=down"}, 1)
		}
	}
	return &b
}
