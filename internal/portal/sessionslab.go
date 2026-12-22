package portal

import (
	"net/http"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the Sessions page (docs/portal.md, section 6b). /sessions lists the sessions of all hosts, and
// /<host>/sessions those of one host. Chips switch between them.

// sessionStates are the states of the State filter.
var sessionStates = []string{"starting", "active", "idle", "broken", "ending", "parked"}

// hostSessions gives this gateway's sessions without their calls and notices, each with its memory.
func (p *Portal) hostSessions() []HostSession {
	mem := map[string]int64{}
	for _, u := range p.srv.Use() {
		mem[u.Session] = u.Memory
	}
	list := p.srv.Sessions("")
	out := make([]HostSession, 0, len(list))
	for _, s := range list {
		s.Calls, s.Notices = nil, nil
		out = append(out, HostSession{SessionInfo: s, Memory: mem[s.Session]})
	}
	return out
}

// sessionRow is a row of the Sessions page.
type sessionRow struct {
	HostSession
	Host string
	// Own is true for a session of this gateway, whose actions the page can send. Down is true when its host does
	// not answer now, so the row shows the last known values.
	Own, Down bool
	// Unit names the units that the session holds, "(none)" when its kind has units and it holds none, or "".
	Unit string
	Lead bool
}

// unitsOf gives the units that a session holds and whether it is the lead, from the units capability's status. The
// status of another host comes through JSON, so its list holds any values.
func unitsOf(s gateway.SessionInfo) (unit string, lead bool) {
	st, ok := s.Capabilities["units"].(map[string]any)
	if !ok {
		return "", false
	}
	var held []string
	switch list := st["held"].(type) {
	case []string:
		held = list
	case []any:
		for _, v := range list {
			if name, ok := v.(string); ok {
				held = append(held, name)
			}
		}
	}
	lead, _ = st["lead"].(bool)
	if len(held) == 0 {
		return "(none)", lead
	}
	return strings.Join(held, ", "), lead
}

// sessionsView is the data of the Sessions page.
type sessionsView struct {
	Rows []sessionRow
	// Host is the host of the page, or "" for all hosts. Hosts are the hosts of the chips.
	Host  string
	Hosts []string
	// Total counts the sessions of the project before the state filter, and HostCount the hosts that answered.
	Total, HostCount int
	Project, State   string
	States           []string
}

// sessionGroup is the sessions of one host.
type sessionGroup struct {
	Host string
	Down bool
	Rows []sessionRow
}

// Groups gives the rows by host. listSessions gives the rows of a host one after another.
func (v sessionsView) Groups() []sessionGroup {
	var groups []sessionGroup
	for _, row := range v.Rows {
		if n := len(groups); n == 0 || groups[n-1].Host != row.Host {
			groups = append(groups, sessionGroup{Host: row.Host, Down: row.Down})
		}
		last := &groups[len(groups)-1]
		last.Rows = append(last.Rows, row)
	}
	return groups
}

// listSessions gives the rows of the hosts, filtered by the project and the state of the query.
func (p *Portal) listSessions(r *http.Request, hosts []hostRow, v *sessionsView) {
	q := r.URL.Query()
	v.Project, v.State, v.States = q.Get("project"), q.Get("state"), sessionStates
	now := p.opt.Now()
	for _, h := range hosts {
		if h.Known {
			v.HostCount++
		}
		for _, s := range h.Info.Sessions {
			if v.Project != "" && s.Project != v.Project {
				continue
			}
			v.Total++
			if v.State != "" && uiState(s.SessionInfo, now).Key != v.State {
				continue
			}
			row := sessionRow{HostSession: s, Host: h.Name, Own: h.Self, Down: h.Down != ""}
			row.Unit, row.Lead = unitsOf(s.SessionInfo)
			v.Rows = append(v.Rows, row)
		}
	}
}

// allSessionsPage lists the sessions of all hosts: this gateway's now, and each peer's as the hub last read them.
func (p *Portal) allSessionsPage(w http.ResponseWriter, r *http.Request) {
	v := sessionsView{Hosts: p.hostsOf()}
	p.listSessions(r, p.hostRows(r.Context()), &v)
	p.render(w, r, http.StatusOK, "sessions", "Sessions", "sessions", v)
}

// sessionsPage lists the sessions of this gateway's host.
func (p *Portal) sessionsPage(w http.ResponseWriter, r *http.Request) {
	v := sessionsView{Host: p.cfg.Host, Hosts: hubOfContext(r.Context()).Hosts}
	self := hostRow{Name: p.cfg.Host, Self: true, Known: true, Info: HostInfo{Sessions: p.hostSessions()}}
	p.listSessions(r, []hostRow{self}, &v)
	p.render(w, r, http.StatusOK, "sessions", "Sessions", "sessions", v)
}
