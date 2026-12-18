package gateway

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
)

// This file is the part of a kind's config that says which tools a client sees, and the kind's extra endpoints
// (docs/design.md, section 14e).

// ToolFilter says which of the server's tools a client may list and call. It gives Allow or Deny, not both. It does
// not apply to the gateway's injected tools.
type ToolFilter struct {
	// Allow, when set, are the only tools of the server that a client sees.
	Allow []string `json:"allow,omitempty"`
	// Deny, when set, are tools of the server that a client does not see.
	Deny []string `json:"deny,omitempty"`
}

// Allows reports whether a client may see and call the server's tool name. A nil filter allows each tool.
func (f *ToolFilter) Allows(name string) bool {
	switch {
	case f == nil:
		return true
	case f.Allow != nil:
		return slices.Contains(f.Allow, name)
	}
	return !slices.Contains(f.Deny, name)
}

// complete checks the lists: one of them, with names that are not empty and not repeated.
func (f *ToolFilter) complete() error {
	switch {
	case len(f.Allow) > 0 && len(f.Deny) > 0:
		return errors.New("tools: give allow or deny, not both")
	case len(f.Allow) == 0 && len(f.Deny) == 0:
		return errors.New("tools: give a list of names in allow or in deny")
	}
	names := slices.Concat(f.Allow, f.Deny)
	for i, n := range names {
		if n == "" {
			return errors.New("tools: a tool name is empty")
		}
		if slices.Contains(names[:i], n) {
			return fmt.Errorf("tools: %q is in the list twice", n)
		}
	}
	return nil
}

// names gives the names in the filter's list.
func (f *ToolFilter) names() []string {
	if f == nil {
		return nil
	}
	return slices.Concat(f.Allow, f.Deny)
}

// EndpointConfig is one more MCP address of each project of a kind: /<project>/<name>/mcp. Its sessions are
// sessions of the project. Only the server and the tools that a client sees can differ.
type EndpointConfig struct {
	// Server is how to start the endpoint's server. It takes the same templates as the kind's server. Without it,
	// the endpoint runs the kind's server.
	Server *ServerCommand `json:"server,omitempty"`
	// Tools filter the endpoint's server tools. The kind's Tools do not apply to the endpoint.
	Tools *ToolFilter `json:"tools,omitempty"`
}

var endpointName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// reservedEndpoints are names that a transport or a check could need under a project's path, such as /<project>/sse.
var reservedEndpoints = []string{"mcp", "sse", "message", "messages", "ws", "health", "healthz", "status"}

// completeEndpoints checks the kind's tool filter and its endpoints.
func (k *Kind) completeEndpoints() error {
	if k.Tools != nil {
		if err := k.Tools.complete(); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(k.Endpoints)) {
		if err := k.Endpoints[name].check(name, k.runner != ""); err != nil {
			return fmt.Errorf("endpoint %s: %w", name, err)
		}
	}
	return nil
}

// check checks one endpoint. An endpoint of a kind on a remote runner takes its server from the runner's config, so it
// may have no tools and no server here.
func (e EndpointConfig) check(name string, remote bool) error {
	switch {
	case remote && e.Server != nil:
		return errors.New("server is set, but the kind runs on a remote runner: the runner's config holds the endpoint's server")
	case !endpointName.MatchString(name):
		return errors.New("use 1 to 32 of a-z, 0-9 and -, starting with a letter or digit")
	case slices.Contains(reservedEndpoints, name):
		return fmt.Errorf("the name is kept for the gateway's own paths: do not use %v", reservedEndpoints)
	case e.Server == nil && e.Tools == nil && !remote:
		return errors.New("give a server, tools, or both: without them it is the same as the project's own endpoint")
	case e.Server != nil && (len(e.Server.Command) == 0 || !filepath.IsAbs(e.Server.Command[0])):
		return errors.New("server.command must start with an absolute path")
	case e.Tools != nil:
		return e.Tools.complete()
	}
	return nil
}
