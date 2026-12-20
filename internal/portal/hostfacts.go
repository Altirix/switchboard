package portal

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"

	"github.com/Altirix/switchboard/internal/authz"
	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is what the hub knows of each host's projects. The scopes read it for their rule and the edge's check
// (internal/authz).

// HostProject is a project of a host, with what the scope rule needs.
type HostProject struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Pushes is true when the project's kind pushes to git through the relay. Data is true when its kind holds the
	// owner's private data.
	Pushes bool `json:"pushes,omitempty"`
	Data   bool `json:"data,omitempty"`
	// Web is true when the project's kind reads the web. An older gateway sends none.
	Web bool `json:"web,omitempty"`
	// Live counts the project's live sessions, Parked its parked ones, and Max is its session limit. An
	// older gateway sends none of them, so Max is 0.
	Live   int `json:"live,omitempty"`
	Parked int `json:"parked,omitempty"`
	Max    int `json:"max,omitempty"`
	// Relay is the relay's state, when the project's kind uses the relay. RelayKnown is false before its first
	// report.
	Relay      *relaycap.ProjectState `json:"relay,omitempty"`
	RelayKnown bool                   `json:"relayKnown,omitempty"`
}

// localProjects gives this gateway's projects for the scope rule.
func (p *Portal) localProjects() []HostProject {
	pushes, data, web := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, k := range p.srv.Kinds() {
		pushes[k.Name], data[k.Name], web[k.Name] = k.Has("relay"), k.Data, k.Web
	}
	projects := p.srv.Projects()
	out := make([]HostProject, 0, len(projects))
	for _, pr := range projects {
		out = append(out, HostProject{Name: pr.Name, Kind: pr.Kind, Pushes: pushes[pr.Kind], Data: data[pr.Kind], Web: web[pr.Kind]})
	}
	return out
}

// hostProjects gives this gateway's projects for the hub: the scope rule's facts, and the sessions and relay state
// that the overview shows.
func (p *Portal) hostProjects(ctx context.Context) []HostProject {
	out := p.localProjects()
	parked := map[string]int{}
	for _, s := range p.srv.Sessions("") {
		if s.State == gateway.StateParked {
			parked[s.Project]++
		}
	}
	limit := map[string]int{}
	for _, pr := range p.srv.Projects() {
		limit[pr.Name] = pr.MaxSessions
	}
	for i := range out {
		hp := &out[i]
		hp.Live, hp.Parked, hp.Max = p.srv.Live(hp.Name), parked[hp.Name], limit[hp.Name]
		if p.relayKinds[hp.Kind] {
			st, ok := p.opt.Relay.State(ctx, hp.Name)
			hp.Relay, hp.RelayKnown = &st, ok
		}
	}
	return out
}

// mcpPrefix gives the path of a host's MCP addresses at the edge, from its mcpBase. Without one, the portal shows
// https://<edge>/<host>, so the path is /<host>.
func mcpPrefix(base, host string) string {
	if base == "" {
		return "/" + host
	}
	u, err := url.Parse(base)
	if err != nil {
		return "/" + host
	}
	return strings.TrimSuffix(u.Path, "/")
}

// hubHosts tells the scopes what the hub knows of each host.
type hubHosts struct{ p *Portal }

func (h hubHosts) Self() string { return h.p.cfg.Host }

func (h hubHosts) Peers() []string { return slices.Collect(maps.Keys(h.p.peers())) }

func (h hubHosts) Facts(host string) authz.Facts { return h.p.facts(host) }

// facts gives what the hub knows of a host.
func (p *Portal) facts(host string) authz.Facts {
	byName := func(list []HostProject) map[string]authz.Project {
		m := make(map[string]authz.Project, len(list))
		for _, hp := range list {
			m[hp.Name] = authz.Project{Kind: hp.Kind, Pushes: hp.Pushes, Data: hp.Data, Web: hp.Web}
		}
		return m
	}
	if host == p.cfg.Host {
		return authz.Facts{Known: true, Projects: byName(p.localProjects()), Prefix: mcpPrefix(p.cfg.MCPBase, host)}
	}
	pe := p.peers()[host]
	if pe == nil {
		return authz.Facts{}
	}
	pe.mu.Lock()
	defer pe.mu.Unlock()
	// The prefix is the hub's own, not the mcpBase that the peer reports.
	return authz.Facts{Known: !pe.contact.IsZero(), Projects: byName(pe.info.Projects), Prefix: pe.prefix}
}
