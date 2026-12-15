package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// maxToolPages stops a server that gives a next cursor for ever.
const maxToolPages = 100

type probeResult struct {
	Capabilities json.RawMessage
	ServerInfo   json.RawMessage
	Instructions string
	Tools        []json.RawMessage
}

// Probe starts each project's server once, reads its capabilities and tools, and stops it (docs/design.md, section
// 5.1, step 1). The gateway answers initialize and the first tools/list from this.
func (s *Server) Probe(ctx context.Context) error {
	for _, p := range s.projects {
		r, err := s.probeOne(ctx, p)
		if err != nil {
			return fmt.Errorf("probe %s: %w", p.Name, err)
		}
		p.probe = r
		s.opt.Log.Info("probe", "project", p.Name, "tools", len(r.Tools))
	}
	return nil
}

func (s *Server) probeOne(ctx context.Context, p *project) (probeResult, error) {
	dir := filepath.Join(s.cfg.StateDir, "probe", p.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return probeResult{}, fmt.Errorf("probe directory: %w", err)
	}
	env := []string{"SWITCHBOARD_PROJECT=" + p.Name, "SWITCHBOARD_PROBE=1", "SWITCHBOARD_WORKDIR=" + dir}
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	proc, err := child.Start(child.Spec{
		Path: p.Command[0], Args: p.Command[1:], Dir: dir, Env: env,
		Stderr: &logWriter{log: s.opt.Log, session: "probe-" + p.Name},
	})
	if err != nil {
		return probeResult{}, err
	}
	defer proc.Stop(time.Duration(p.StopGrace))
	return probeCalls(ctx, proc)
}

func probeCalls(ctx context.Context, proc *child.Process) (probeResult, error) {
	initParams, err := json.Marshal(map[string]any{
		"protocolVersion": SupportedVersions[0],
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "switchboard-probe", "version": "1"},
	})
	if err != nil {
		return probeResult{}, fmt.Errorf("initialize params: %w", err)
	}
	var init struct {
		Capabilities json.RawMessage `json:"capabilities"`
		ServerInfo   json.RawMessage `json:"serverInfo"`
		Instructions string          `json:"instructions"`
	}
	if err := callInto(ctx, proc, "initialize", initParams, &init); err != nil {
		return probeResult{}, err
	}
	if err := proc.Send(jsonrpc.NewNotification("notifications/initialized", nil)); err != nil {
		return probeResult{}, fmt.Errorf("initialized: %w", err)
	}
	r := probeResult{Capabilities: init.Capabilities, ServerInfo: init.ServerInfo, Instructions: init.Instructions}
	cursor := ""
	for range maxToolPages {
		params, err := json.Marshal(map[string]any{"cursor": cursor})
		if err != nil {
			return probeResult{}, fmt.Errorf("tools/list params: %w", err)
		}
		if cursor == "" {
			params = json.RawMessage(`{}`)
		}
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
		cursor = page.NextCursor
	}
	return probeResult{}, fmt.Errorf("tools/list gave more than %d pages", maxToolPages)
}

func callInto(ctx context.Context, proc *child.Process, method string, params json.RawMessage, into any) error {
	resp, err := proc.Call(ctx, method, params)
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
