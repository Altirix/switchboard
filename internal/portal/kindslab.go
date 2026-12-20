package portal

import (
	"context"
	"net/http"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the Kinds and Views pages (docs/portal.md, sections 6n and 6f). On the hub they list the kinds and
// views of all hosts: this gateway's now, and each peer's as the hub last read them. A peer lists its own.

// kindRow is a row of the Kinds page: a kind of one host.
type kindRow struct {
	gateway.KindInfo
	Host string
	// Prefix is the path of the host's MCP addresses at the edge, such as /rea.
	Prefix string
	// Down is true when the host does not answer now: the row shows its last known values.
	Down bool
}

// labHosts gives the hosts that a lab page lists, and whether they are all the hosts of the lab. On the hub, they
// are all its hosts. A peer knows only itself.
func (p *Portal) labHosts(ctx context.Context) ([]hostRow, bool) {
	if p.hosts.open {
		return p.hostRows(ctx), true
	}
	return []hostRow{{Name: p.cfg.Host, Info: p.hostInfo(ctx), Self: true, Known: true}}, false
}

// kindRows gives the kinds of each host, the hub's own first.
func kindRows(hosts []hostRow) []kindRow {
	var rows []kindRow
	for _, h := range hosts {
		for _, k := range h.Info.KindDetails {
			rows = append(rows, kindRow{KindInfo: k, Host: h.Name, Prefix: mcpPrefix(h.Info.MCPBase, h.Name), Down: h.Down != ""})
		}
	}
	return rows
}

// kindsPage is the data of the Kinds page: the rows of the hosts that it lists, whether they are all the lab's
// hosts, the row that it details, this gateway's kinds, and the hub.
type kindsPage struct {
	Rows   []kindRow
	All    bool
	Picked *kindRow
	Kinds  []gateway.KindInfo
	Hub    string
}

// kindsPage lists the kinds, and the details of the one that the query names by host and kind, or else the first.
func (p *Portal) kindsPage(w http.ResponseWriter, r *http.Request) {
	hosts, all := p.labHosts(r.Context())
	rows := kindRows(hosts)
	q := r.URL.Query()
	var picked *kindRow
	for i := range rows {
		if rows[i].Host == q.Get("host") && rows[i].Name == q.Get("kind") {
			picked = &rows[i]
		}
	}
	if picked == nil {
		// The list is never empty: the config refuses a gateway without kinds, and the page lists its own.
		picked = &rows[0]
	}
	p.render(w, r, http.StatusOK, "kinds", "Kinds", "kinds", kindsPage{
		Rows: rows, All: all, Picked: picked, Kinds: p.srv.Kinds(), Hub: hubOfContext(r.Context()).Hub,
	})
}

// labView is a row of the Views page: a view of one host's kind.
type labView struct {
	viewRow
	Host string
	Down bool
}

// labViews gives the views of each host's kinds, with their sessions.
func labViews(hosts []hostRow) []labView {
	var rows []labView
	for _, h := range hosts {
		for _, k := range h.Info.KindDetails {
			if k.View == nil {
				continue
			}
			row := labView{viewRow: viewRow{Kind: k.Name, ViewConfig: k.View}, Host: h.Name, Down: h.Down != ""}
			for _, s := range h.Info.Sessions {
				if s.Kind != k.Name {
					continue
				}
				row.Sessions = append(row.Sessions, s.SessionInfo)
				if k.View.PerSession() && hasDisplay(s.SessionInfo) {
					row.Live = append(row.Live, s.SessionInfo)
				}
			}
			rows = append(rows, row)
		}
	}
	return rows
}
