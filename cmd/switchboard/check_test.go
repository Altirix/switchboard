package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckPassesAConfigWhoseHostIsNotReady checks each role's config as a Nix build does: the state folder, the
// secret files, the socket and the view's folder do not exist, and the check must still pass.
func TestCheckPassesAConfigWhoseHostIsNotReady(t *testing.T) {
	t.Parallel()
	// A short path: a sidecar's socket path in the state folder must fit in 107 bytes.
	absent := "/absent"
	for role, cfg := range map[string]map[string]any{
		"gateway": {
			"listen": "127.0.0.1:0", "stateDir": filepath.Join(absent, "state"),
			"relay":  map[string]any{"listen": "127.0.0.1:0", "secretFile": filepath.Join(absent, "relay-secret")},
			"runner": map[string]any{"socket": filepath.Join(absent, "runner.sock"), "tokenFile": filepath.Join(absent, "runner-local")},
			"portal": map[string]any{
				"listen": "127.0.0.1:0", "trustedProxies": []string{"127.0.0.1"},
				"hub": map[string]any{"address": "192.0.2.1", "tokenFile": filepath.Join(absent, "hub-token")},
			},
			"kinds": map[string]any{"browser": map[string]any{
				"capabilities": []string{"sidecars", "view"}, "server": map[string]any{"command": []string{filepath.Join(absent, "server")}},
				"sidecars": map[string]any{"display": map[string]any{"command": []string{filepath.Join(absent, "websockify")}}},
				"view":     map[string]any{"type": "vnc", "sidecar": "display", "web": filepath.Join(absent, "novnc")},
			}, "web": map[string]any{}},
			"runners": map[string]any{
				"listen": "127.0.0.1:0", "certFile": filepath.Join(absent, "runners.crt"), "keyFile": filepath.Join(absent, "runners.key"),
				"remote": map[string]any{"web": map[string]any{"tokenFile": filepath.Join(absent, "runner-web"), "kinds": []string{"web"}}},
			},
		},
		"remote-runner": {
			"gateway": "https://192.0.2.1:8403", "name": "web", "tokenFile": filepath.Join(absent, "runner-web"),
			"caFile": filepath.Join(absent, "ca.pem"), "stateDir": filepath.Join(absent, "state"), "group": "no-such-group-x",
			"kinds": map[string]any{"web": map[string]any{"user": "no-such-user-x", "server": map[string]any{"command": []string{filepath.Join(absent, "server")}}}},
		},
		"edge": {
			"listeners": map[string]any{"mcp": map[string]any{"address": "systemd"}}, "metrics": "127.0.0.1:15020",
			"servers": map[string]any{"time": map[string]any{"url": "http://192.0.2.1:8090/mcp"}},
			"paths":   map[string]any{"/time/mcp": map[string]any{"servers": []string{"time"}}},
		},
		"relay": {
			"gateway": "http://192.0.2.1:8412", "secretFile": filepath.Join(absent, "relay-secret"),
			"stateDir": filepath.Join(absent, "relay-state"), "deployKeys": true,
		},
		"runner": {
			"gateway": "unix:" + filepath.Join(absent, "runner.sock"), "shared": true, "tokenFile": filepath.Join(absent, "runner-local"),
			"stateDir": filepath.Join(absent, "state"), "group": "no-such-group-x", "kinds": map[string]any{"browser": map[string]any{
				"user": "no-such-user-x", "memoryMax": "2G", "server": map[string]any{"command": []string{filepath.Join(absent, "server")}},
			}},
		},
	} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			path := writeJSON(t, cfg)
			var out, errOut bytes.Buffer

			code := run(context.Background(), []string{role, "-check", "-config", path}, &out, &errOut)

			if code != 0 || errOut.Len() != 0 {
				t.Fatalf("code %d, stderr %q: want a valid config", code, errOut.String())
			}
			if !strings.Contains(out.String(), path) || !strings.Contains(out.String(), "at start") {
				t.Errorf("stdout %q: want the config's path and what start checks", out.String())
			}
		})
	}
}

// TestCheckReportsEveryProblem checks that a config with problems in several parts gives each problem, each on
// its own line, not only the first.
func TestCheckReportsEveryProblem(t *testing.T) {
	t.Parallel()
	for role, tc := range map[string]struct {
		cfg  map[string]any
		want []string
	}{
		"gateway": {
			cfg: map[string]any{
				"listen": "", "stateDir": "/var/lib/switchboard",
				"kinds": map[string]any{
					"alpha": map[string]any{"server": map[string]any{"command": []string{"relative/server"}}},
					"beta":  map[string]any{"capabilities": []string{"no-such-capability"}, "server": map[string]any{"command": []string{"/bin/server"}}},
				},
				"portal": map[string]any{"listen": "127.0.0.1:0"},
			},
			want: []string{"listen is empty", "kind alpha", "kind beta", "portal"},
		},
		"edge": {
			cfg: map[string]any{
				"listeners": map[string]any{"mcp": map[string]any{"address": "0.0.0.0:1"}},
				"servers":   map[string]any{"time": map[string]any{"url": "ftp://192.0.2.1"}}, "paths": map[string]any{"/a": map[string]any{"servers": []string{"b"}}},
			},
			want: []string{"listener mcp", "server time", "path /a"},
		},
		"relay": {
			cfg:  map[string]any{"gateway": "ftp://192.0.2.1", "secretFile": "relative", "stateDir": "/var/lib/switchboard-relay"},
			want: []string{"gateway", "secretFile"},
		},
		"runner": {
			cfg: map[string]any{
				"gateway": "unix:run/runner.sock", "shared": true, "tokenFile": "/run/token", "stateDir": "/var/lib/switchboard", "group": "",
				"kinds": map[string]any{"alpha": map[string]any{"user": "root"}, "beta": map[string]any{
					"user": "u", "memoryMax": "lots", "server": map[string]any{"command": []string{"/bin/server"}},
				}},
			},
			want: []string{"gateway", "group", "kind alpha", "kind beta"},
		},
		"remote-runner": {
			cfg: map[string]any{
				"gateway": "https://192.0.2.1", "name": "web", "tokenFile": "/run/token", "caFile": "/etc/ca.pem",
				"stateDir": "/var/lib/sbr", "group": "",
				"kinds": map[string]any{"alpha": map[string]any{"user": "root"}, "beta": map[string]any{"user": "u", "memoryMax": "lots"}},
			},
			want: []string{"gateway", "group", "kind alpha", "kind beta"},
		},
	} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			path := writeJSON(t, tc.cfg)
			var out, errOut bytes.Buffer

			code := run(context.Background(), []string{role, "-check", "-config", path}, &out, &errOut)

			if code != 1 || out.Len() != 0 {
				t.Fatalf("code %d, stdout %q: want a config that is not valid", code, out.String())
			}
			lines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
			if !strings.Contains(lines[0], path) {
				t.Errorf("first line %q does not name the config %s", lines[0], path)
			}
			for _, want := range tc.want {
				if n := countLines(lines[1:], want); n != 1 {
					t.Errorf("%d problem lines name %q, want 1: %q", n, want, errOut.String())
				}
			}
			if len(lines)-1 != len(tc.want) {
				t.Errorf("%d problems, want %d: %q", len(lines)-1, len(tc.want), errOut.String())
			}
		})
	}
}

// countLines counts the lines that hold s.
func countLines(lines []string, s string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, s) {
			n++
		}
	}
	return n
}

func TestCheckRefusesAConfigThatCannotBeRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	notJSON := filepath.Join(dir, "config.json")
	if err := os.WriteFile(notJSON, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"missing file": filepath.Join(dir, "none.json"), "not JSON": notJSON} {
		for _, role := range []string{"gateway", "relay", "runner", "remote-runner"} {
			t.Run(name+"/"+role, func(t *testing.T) {
				t.Parallel()
				var errOut bytes.Buffer

				code := run(context.Background(), []string{role, "-check", "-config", path}, io.Discard, &errOut)

				if code != 1 || !strings.Contains(errOut.String(), path) {
					t.Errorf("code %d, stderr %q: want 1 and the config's path", code, errOut.String())
				}
			})
		}
	}
}

// A gateway config that no edge names clients for passes the check, and the check says what to set.
func TestCheckWarnsWhenNoEdgeNamesTheClients(t *testing.T) {
	t.Parallel()
	path := writeJSON(t, map[string]any{
		"listen": "127.0.0.1:0", "stateDir": filepath.Join(t.TempDir(), "state"),
		"kinds": map[string]any{"code": map[string]any{"server": map[string]any{"command": []string{"/bin/true"}}}},
	})
	var out, errOut bytes.Buffer

	code := run(context.Background(), []string{"gateway", "-check", "-config", path}, &out, &errOut)

	if code != 0 || !strings.Contains(out.String(), "Warning: ") || !strings.Contains(out.String(), "trustedProxies") {
		t.Errorf("code %d, stdout %q, stderr %q: want a pass with a warning", code, out.String(), errOut.String())
	}
}
