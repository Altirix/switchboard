package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/sidecar"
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
	// Sockets of an earlier run are left from sessions that no longer run.
	if err := os.RemoveAll(filepath.Join(s.cfg.StateDir, "sock")); err != nil {
		return fmt.Errorf("old sockets: %w", err)
	}
	for _, name := range s.cfg.KindNames() {
		k := s.kinds[name]
		if k.runner != "" {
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
	sockDir := SocketDir(s.cfg.StateDir, "probe")
	expand := templates("probe", k.name, work, home, k.sockets(sockDir))
	vars := sidecarVars(k.sockets(sockDir))
	maps.Copy(vars, map[string]string{"SWITCHBOARD_PROJECT": k.name, "SWITCHBOARD_PROBE": "1", "SWITCHBOARD_WORKDIR": work, "SWITCHBOARD_HOME": home})
	if ep.name != "" {
		vars["SWITCHBOARD_ENDPOINT"] = ep.name
	}
	req := runner.Request{Kind: k.name, Probe: true, Endpoint: ep.name}
	if len(k.Sidecars) > 0 {
		stop, err := s.probeSidecars(ctx, k, req, expand, sockDir, work, vars)
		if err != nil {
			return probeResult{}, err
		}
		defer stop()
	}
	env := environ(vars)
	for key, v := range ep.server.Env {
		env = append(env, key+"="+expand(v))
	}
	proc, err := s.startServer(ctx, req, child.Spec{
		Path: ep.server.Command[0], Args: expandAll(expand, ep.server.Command[1:]), Dir: work, Env: env,
		Stderr: &logWriter{log: s.opt.Log, session: "probe-" + k.name},
	}, time.Duration(k.StopGrace))
	if err != nil {
		return probeResult{}, err
	}
	defer proc.Stop(time.Duration(k.StopGrace))
	return probeCalls(ctx, proc)
}

// probeSidecars starts the kind's sidecars for the probe. stop stops them and removes their sockets.
func (s *Server) probeSidecars(ctx context.Context, k *kindState, req runner.Request, expand func(string) string, sockDir, work string, vars map[string]string) (stop func(), err error) {
	if err := s.makeSocketDir(sockDir, k); err != nil {
		return nil, err
	}
	grace := time.Duration(k.StopGrace)
	specs := k.sidecarSpecs(expand, sockDir, work, vars, &logWriter{log: s.opt.Log, session: "probe-" + k.name})
	g, err := sidecar.Start(ctx, specs, grace, s.sidecarStarter(req, grace))
	if err != nil {
		return nil, err
	}
	return func() {
		g.Stop(grace)
		_ = os.RemoveAll(sockDir)
	}, nil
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
