package portal

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is what the hub knows of each host's projects, and the rule of scopes: a scope cannot mix web reading
// with anything that holds the owner's data or pushes to git (docs/design.md, section 12.3).

// HostProject is a project of a host, with what the scope rule needs.
type HostProject struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Pushes is true when the project's kind pushes to git through the relay. Data is true when its kind holds the
	// owner's private data.
	Pushes bool `json:"pushes,omitempty"`
	Data   bool `json:"data,omitempty"`
	// Live counts the project's live sessions, Parked its parked ones, and Max is its session limit. An
	// older gateway sends none of them, so Max is 0.
	Live   int `json:"live,omitempty"`
	Parked int `json:"parked,omitempty"`
	Max    int `json:"max,omitempty"`
	// Relay is the relay's state, when the project's kind uses the relay. RelayKnown is false before its first
	// report.
	Relay      *gateway.RelayState `json:"relay,omitempty"`
	RelayKnown bool                `json:"relayKnown,omitempty"`
}

// hostFacts is what the hub knows of one host.
type hostFacts struct {
	// known is false for a host that the hub has not read yet, or does not have.
	known    bool
	projects map[string]HostProject
	// prefix is the path of the host's MCP addresses at the edge, such as /lab, without a / at the end.
	prefix string
}

// localProjects gives this gateway's projects for the scope rule.
func (p *Portal) localProjects() []HostProject {
	pushes, data := map[string]bool{}, map[string]bool{}
	for _, k := range p.srv.Kinds() {
		pushes[k.Name], data[k.Name] = k.Has("relay"), k.Data
	}
	projects := p.srv.Projects()
	out := make([]HostProject, 0, len(projects))
	for _, pr := range projects {
		out = append(out, HostProject{Name: pr.Name, Kind: pr.Kind, Pushes: pushes[pr.Kind], Data: data[pr.Kind]})
	}
	return out
}

// hostProjects gives this gateway's projects for the hub: the scope rule's facts, and the sessions and relay state
// that the overview shows.
func (p *Portal) hostProjects() []HostProject {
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
			st, ok := p.srv.RelayState(hp.Name)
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

// facts gives what the hub knows of a host.
func (p *Portal) facts(host string) hostFacts {
	byName := func(list []HostProject) map[string]HostProject {
		m := make(map[string]HostProject, len(list))
		for _, hp := range list {
			m[hp.Name] = hp
		}
		return m
	}
	if host == p.cfg.Host {
		return hostFacts{known: true, projects: byName(p.localProjects()), prefix: mcpPrefix(p.cfg.MCPBase, host)}
	}
	pe := p.peers()[host]
	if pe == nil {
		return hostFacts{}
	}
	pe.mu.Lock()
	defer pe.mu.Unlock()
	return hostFacts{known: !pe.contact.IsZero(), projects: byName(pe.info.Projects), prefix: mcpPrefix(pe.info.MCPBase, host)}
}

// ruleProblem gives why a scope with these members and profiles breaks the rule, or "". A member that the hub does
// not know counts as one that holds data: the hub cannot show that it does not.
func (p *Portal) ruleProblem(members []ScopeMember, profiles []string) string {
	var web, risky []string
	for _, name := range profiles {
		pr := p.cfg.Profiles[name]
		if pr.Web {
			web = append(web, name)
		}
		if pr.Data {
			risky = append(risky, "profile "+name+" reaches your data")
		}
	}
	for _, m := range members {
		f := p.facts(m.Host)
		hp, ok := f.projects[m.Project]
		switch {
		case !f.known || !ok:
			risky = append(risky, "project "+m.String()+" is not known to the hub")
		case hp.Pushes:
			risky = append(risky, "project "+m.String()+" pushes to git")
		case hp.Data:
			risky = append(risky, "project "+m.String()+" holds your data")
		}
	}
	if len(web) == 0 || len(risky) == 0 {
		return ""
	}
	return fmt.Sprintf("a scope cannot mix web reading (profile %s) with your data or git: %s",
		strings.Join(web, ", "), strings.Join(risky, ", "))
}

// grant gives the profiles that the edge's check opens for a scope now, and the problem when it opens fewer than
// the scope names. A profile that left the config is not opened. When the rest break the rule, none is opened.
func (p *Portal) grant(sc storedScope) (granted []string, problem string) {
	var gone []string
	for _, name := range sc.Profiles {
		if _, ok := p.cfg.Profiles[name]; ok {
			granted = append(granted, name)
		} else {
			gone = append(gone, name)
		}
	}
	if why := p.ruleProblem(sc.Members, granted); why != "" {
		return []string{}, "The check opens none of its profiles: " + why + "."
	}
	if len(gone) > 0 {
		problem = "Not in the config, so not opened: profile " + strings.Join(gone, ", ") + "."
	}
	return orEmpty(granted), problem
}

// checkScope checks the members and the profiles of a scope against what the hub knows now, and the rule. It
// gives them sorted, each once.
func (p *Portal) checkScope(members []ScopeMember, profiles []string) ([]ScopeMember, []string, error) {
	members = slices.Clone(members)
	slices.SortFunc(members, func(a, b ScopeMember) int { return strings.Compare(a.String(), b.String()) })
	members = slices.Compact(members)
	profiles = slices.Clone(profiles)
	slices.Sort(profiles)
	profiles = slices.Compact(profiles)
	if len(members) == 0 && len(profiles) == 0 {
		return nil, nil, badRequest("a scope holds at least one project or profile")
	}
	for _, m := range members {
		f := p.facts(m.Host)
		if !f.known {
			return nil, nil, badRequest("host %q is not known to the hub, or has not answered yet", m.Host)
		}
		if _, ok := f.projects[m.Project]; !ok {
			return nil, nil, badRequest("host %s has no project %q", m.Host, m.Project)
		}
	}
	for _, name := range profiles {
		if _, ok := p.cfg.Profiles[name]; !ok {
			return nil, nil, badRequest("profile %q is not in the config", name)
		}
	}
	if why := p.ruleProblem(members, profiles); why != "" {
		return nil, nil, badRequest("%s", why)
	}
	return members, profiles, nil
}
