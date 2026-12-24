package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/runner"
)

// maxToolPages stops a server that gives a next cursor for ever.
const maxToolPages = 100

type probeResult struct {
	Capabilities json.RawMessage
	ServerInfo   json.RawMessage
	Instructions string
	Tools        []json.RawMessage
}

// Probe starts each kind's server once, reads its capabilities and tools, and stops it (docs/design.md, section
// 5.1, step 1). An endpoint with a server of its own gets a probe too. The gateway answers initialize and the first
// tools/list from this.
func (s *Server) Probe(ctx context.Context) error {
	// Sockets of an earlier run are left from sessions that no longer run. The runner of the gateway's host owns
	// them when there is one.
	if s.cfg.Runner == nil {
		if err := os.RemoveAll(filepath.Join(s.cfg.StateDir, "sock")); err != nil {
			return fmt.Errorf("old sockets: %w", err)
		}
	}
	for _, name := range s.cfg.KindNames() {
		k := s.kinds[name]
		if k.runs != "" {
			continue // probeRemote probes it when its runner connects.
		}
		for _, epName := range append([]string{""}, k.endpointNames()...) {
			ep := k.endpoints[epName]
			if !ep.own {
				ep.setProbe(k.main().probed())
				s.warnMissing(k, ep)
				continue
			}
			r, err := s.probeEndpoint(ctx, k, ep)
			if err != nil {
				return fmt.Errorf("probe %s: %w", strings.TrimSpace(name+" "+epName), err)
			}
			ep.setProbe(r)
			s.opt.Log.Info("probe", "kind", name, "endpoint", epName, "tools", len(r.Tools))
			s.warnMissing(k, ep)
		}
	}
	return nil
}

// warnMissing logs the names of an endpoint's tool filter that its server did not list.
func (s *Server) warnMissing(k *kindState, ep *endpoint) {
	if m := ep.missing(); len(m) > 0 {
		s.opt.Log.Warn("the server does not list tools that the tools filter names", "kind", k.name, "endpoint", ep.name, "tools", strings.Join(m, ","))
	}
}

// probeEndpoint runs an endpoint's server in a folder of its own. The templates point into it, so the server finds
// the folders that it expects. A named endpoint's folder is in the kind's probe folder, where the runner allows it.
func (s *Server) probeEndpoint(ctx context.Context, k *kindState, ep *endpoint) (probeResult, error) {
	dir := filepath.Join(s.cfg.StateDir, "probe", k.name)
	if ep.name != "" {
		dir = filepath.Join(dir, "endpoints", ep.name)
	}
	work, home := filepath.Join(dir, "work"), filepath.Join(dir, "home")
	for _, d := range []string{work, home} {
		if err := os.MkdirAll(d, 0o770); err != nil { //nolint:gosec // G301: as for a session's folders.
			return probeResult{}, fmt.Errorf("probe directory: %w", err)
		}
	}
	pl := &runner.Session{
		ID: "probe", Project: k.name, Endpoint: ep.name, Probe: true, Workdir: work, Home: home,
		Sockets: runner.SocketDir(s.cfg.StateDir, "probe"), Sidecars: k.Sidecars,
	}
	grace, stderr := time.Duration(k.StopGrace), &logWriter{log: s.opt.Log, session: "probe-" + k.name}
	if len(k.Sidecars) > 0 {
		g, err := startSidecars(ctx, pl, grace, stderr)
		if err != nil {
			return probeResult{}, err
		}
		defer func() {
			g.Stop(grace)
			_ = os.RemoveAll(pl.Sockets)
		}()
	}
	argv, env := pl.Expand(ep.server.Command, ep.server.Env)
	proc, err := startServer(s.answerServer, func(onMessage func(jsonrpc.Message)) (*child.Process, error) {
		return child.Start(child.Spec{Path: argv[0], Args: argv[1:], Dir: work, Env: env, Stderr: stderr, OnMessage: onMessage})
	})
	if err != nil {
		return probeResult{}, err
	}
	defer proc.Stop(grace)
	return probeCalls(ctx, proc)
}

// auditTarget is the target of the session's start and end in the audit: its endpoint, and the runner of a remote
// kind, such as "cli, runner web".
func (s *Session) auditTarget() string {
	return strings.TrimPrefix(strings.TrimSuffix(s.endpoint.name+", "+s.project.kind.where(), ", "), ", ")
}

// where names the host that runs the kind, for the audit: "runner <name>", or "" for the gateway's own host.
func (k *kindState) where() string {
	if k.runner == "" {
		return ""
	}
	return "runner " + k.runner
}

func probeCalls(ctx context.Context, proc *child.Process) (probeResult, error) {
	initParams := map[string]any{
		"protocolVersion": SupportedVersions[0],
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "switchboard-probe", "version": "1"},
	}
	var init struct {
		Capabilities json.RawMessage `json:"capabilities"`
		ServerInfo   json.RawMessage `json:"serverInfo"`
		Instructions string          `json:"instructions"`
	}
	if err := callInto(ctx, proc, "initialize", initParams, &init); err != nil {
		return probeResult{}, err
	}
	if err := proc.Send(ctx, jsonrpc.NewNotification("notifications/initialized", nil)); err != nil {
		return probeResult{}, fmt.Errorf("initialized: %w", err)
	}
	r := probeResult{Capabilities: init.Capabilities, ServerInfo: init.ServerInfo, Instructions: init.Instructions}
	var params struct {
		Cursor string `json:"cursor,omitempty"`
	}
	for range maxToolPages {
		var page struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := callInto(ctx, proc, "tools/list", params, &page); err != nil {
			return probeResult{}, err
		}
		r.Tools = append(r.Tools, page.Tools...)
		if page.NextCursor == "" {
			return r, nil
		}
		params.Cursor = page.NextCursor
	}
	return probeResult{}, fmt.Errorf("tools/list gave more than %d pages", maxToolPages)
}

func callInto(ctx context.Context, proc *child.Process, method string, params, into any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("%s params: %w", method, err)
	}
	resp, err := proc.Call(ctx, method, b)
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("%s: %w", method, resp.Error)
	}
	if err := json.Unmarshal(resp.Result, into); err != nil {
		return fmt.Errorf("%s result: %w", method, err)
	}
	return nil
}
