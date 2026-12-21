package portal

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"

	"github.com/Altirix/switchboard/internal/authz"
)

// This file is what the hub knows of each host's projects. The scopes read it for their rule and the edge's check
// (internal/authz).

// HostProject is a project of a host. What its kind reads and holds is not here: the hub takes that from its own
// config (facts).
type HostProject struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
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

// hostProjects gives this gateway's projects for the hub, with the sessions and relay state that the overview shows.
func (p *Portal) hostProjects(ctx context.Context) []HostProject {
	projects := p.srv.Projects()
	out := make([]HostProject, len(projects))
	for i, pr := range projects {
		st := p.srv.Drained(pr.Name)
		hp := &out[i]
		*hp = HostProject{Name: pr.Name, Kind: pr.Kind, Live: st.Live, Parked: st.Parked, Max: pr.MaxSessions}
		if p.usesRelay(hp.Kind) {
			rs, ok := p.opt.Relay.State(ctx, hp.Name)
			hp.Relay, hp.RelayKnown = &rs, ok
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

// facts gives what the hub knows of a host. What a kind reads and holds, and the prefix, come from the hub's own
// config, also for a peer: a peer runs hostile samples, so the hub takes only the names of its projects and kinds.
func (p *Portal) facts(host string) authz.Facts {
	projects := map[string]authz.Project{}
	if host == p.cfg.Host {
		for _, pr := range p.srv.Projects() {
			k := p.kind(pr.Kind)
			projects[pr.Name] = authz.Project{Kind: pr.Kind, Pushes: k.Has("relay"), Data: k.Data, Web: k.Web}
		}
		return authz.Facts{Known: true, Projects: projects, Prefix: mcpPrefix(p.cfg.MCPBase, host)}
	}
	pe := p.peers()[host]
	if pe == nil {
		return authz.Facts{}
	}
	pe.mu.Lock()
	defer pe.mu.Unlock()
	for _, hp := range pe.info.Projects {
		k, declared := pe.kinds[hp.Kind]
		projects[hp.Name] = authz.Project{Kind: hp.Kind, Pushes: k.Pushes, Data: k.Data, Web: k.Web, Undeclared: !declared}
	}
	return authz.Facts{Known: !pe.contact.IsZero(), Projects: projects, Prefix: pe.prefix}
}
