package portal

import (
	"context"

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

func newJackRow(all []jack) jackRow {
	shown := min(len(all), boardJacks)
	return jackRow{Jacks: all[:shown], More: len(all) - shown}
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
		out = append(out, bay{h, newJackRow(p.hostJacks(h))})
	}
	return out
}

// hostJacks gives a jack for each session of a host, parked first, and then its free ones.
func (p *Portal) hostJacks(h hostRow) []jack {
	jacks := make([]jack, 0, len(h.Info.Sessions))
	live := 0
	for _, s := range h.Info.Sessions {
		st := uiState(s.SessionInfo, p.opt.Now())
		if s.State != gateway.StateParked {
			live++
		}
		jacks = append(jacks, jack{st.Key, s.Project + ", " + s.Client + ": " + st.Word, "/" + h.Name + "/sessions/" + s.Session})
	}
	// An older gateway gives the number of its sessions only.
	for ; live < h.Info.Live; live++ {
		jacks = append(jacks, jack{"active", "A live session", "/" + h.Name + "/sessions"})
	}
	for ; live < h.Info.Max; live++ {
		jacks = append(jacks, jack{})
	}
	return jacks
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
	jacks := make([]jack, 0, len(list))
	for _, e := range list {
		if e.Up {
			b.Up++
			jacks = append(jacks, jack{"up", e.Target + ": Up", "/endpoints"})
		} else {
			jacks = append(jacks, jack{"down", e.Target + ": Down", "/endpoints?state=down"})
		}
	}
	b.jackRow = newJackRow(jacks)
	return &b
}
