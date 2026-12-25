package gateway

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file is a kind's endpoints at run time: which server a session starts, and which of its tools a client sees
// (docs/design.md, section 14e).

// endpoint is one MCP address of each project of a kind. The project's own endpoint, /<project>/mcp, has the name
// "". A named one is at /<project>/<name>/mcp.
type endpoint struct {
	name   string
	server runner.Command
	tools  *ToolFilter
	// own is true when the endpoint has a server of its own, so the probe runs it. Else it shares the probe of the
	// project's own endpoint.
	own bool
	// seen is the endpoint's last probe. A remote kind has none until its runner first connects, and it changes at
	// each connection of the runner, while sessions read it.
	seen atomic.Pointer[seenProbe]
}

// seenProbe is what the endpoint's server gave at a probe. probe's tools are all the server's tools. listed are
// those that the filter allows.
type seenProbe struct {
	probe  probeResult
	listed []json.RawMessage
}

// probed gives the endpoint's last probe, or none before the first.
func (e *endpoint) probed() probeResult {
	if p := e.seen.Load(); p != nil {
		return p.probe
	}
	return probeResult{}
}

// listedTools gives the tools of the last probe that the filter allows.
func (e *endpoint) listedTools() []json.RawMessage {
	if p := e.seen.Load(); p != nil {
		return p.listed
	}
	return nil
}

// newEndpoints makes the kind's endpoints. A name in a tool filter that is an injected tool is an error: the
// filters apply only to the server's tools, so the name would do nothing.
func (k *kindState) newEndpoints() error {
	k.endpoints = map[string]*endpoint{"": {server: k.Server, tools: k.Tools, own: true}}
	for name, c := range k.Endpoints {
		ep := &endpoint{name: name, server: k.Server, tools: c.Tools}
		if c.Server != nil {
			ep.server, ep.own = *c.Server, true
		}
		k.endpoints[name] = ep
	}
	for _, ep := range k.endpoints {
		for _, n := range ep.tools.names() {
			if _, ok := k.tools[n]; ok {
				return fmt.Errorf("kind %s: tools of %s name %q, a tool of the gateway: the lists apply to the server's tools only", k.name, ep.label(), n)
			}
		}
	}
	return nil
}

// main is the project's own endpoint.
func (k *kindState) main() *endpoint { return k.endpoints[""] }

// endpointNames gives the names of the kind's named endpoints, sorted.
func (k *kindState) endpointNames() []string {
	return slices.Sorted(maps.Keys(k.Endpoints))
}

// label names the endpoint in a message.
func (e *endpoint) label() string {
	if e.name == "" {
		return "the project's own endpoint"
	}
	return "endpoint " + e.name
}

// setProbe keeps a probe's result, with the tools that the filter allows.
func (e *endpoint) setProbe(r probeResult) {
	e.seen.Store(&seenProbe{probe: r, listed: e.visible(r.Tools)})
}

// visible gives the tools that the endpoint's filter allows. It reads the "name" key as a client does: exactly.
func (e *endpoint) visible(tools []json.RawMessage) []json.RawMessage {
	if e.tools == nil {
		return tools
	}
	out := make([]json.RawMessage, 0, len(tools))
	for _, t := range tools {
		var def map[string]json.RawMessage
		var name string
		if json.Unmarshal(t, &def) == nil && json.Unmarshal(def["name"], &name) == nil && e.tools.Allows(name) {
			out = append(out, t)
		}
	}
	return out
}

// missing gives the names in the endpoint's filter that its server did not list at the probe. Such a name is often
// a typing mistake, but a server may add the tool later.
func (e *endpoint) missing() []string {
	have := map[string]bool{}
	for _, t := range e.probed().Tools {
		var def struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(t, &def) == nil {
			have[def.Name] = true
		}
	}
	var out []string
	for _, n := range e.tools.names() {
		if !have[n] {
			out = append(out, n)
		}
	}
	return out
}

// refuse is the error for a call of a tool that the endpoint's filter does not allow. It is the error of an unknown
// tool: the client did not see the tool in tools/list. The text does not repeat the tool's name, which the client
// chose and has already.
func (e *endpoint) refuse(id json.RawMessage) jsonrpc.Message {
	return jsonrpc.NewError(id, jsonrpc.CodeInvalidParams, "unknown tool: "+e.label()+" does not offer it; tools/list gives the tools that it offers")
}

// route finds the project and the endpoint of a request path: /<project>/mcp or /<project>/<endpoint>/mcp. It
// gives nil when there is none.
func (s *Server) route(path string) (*project, *endpoint) {
	rest, ok := strings.CutSuffix(strings.TrimPrefix(path, "/"), "/mcp")
	if !ok {
		return nil, nil
	}
	name, epName, _ := strings.Cut(rest, "/")
	p := s.project(name)
	if p == nil {
		return nil, nil
	}
	if epName == "" && name != rest {
		return nil, nil
	}
	// The endpoint is found by its stored name, so nothing of the request's path goes on in it.
	for _, ep := range p.kind.endpoints {
		if ep.name == epName {
			return p, ep
		}
	}
	return nil, nil
}
