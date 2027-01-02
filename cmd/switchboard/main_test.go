package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/cap/services"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

const wait = 30 * time.Second

func TestRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		args               []string
		code               int
		wantOut, wantError string
	}{
		{name: "version prints the version", args: []string{"version"}, code: 0, wantOut: "dev\n"},
		{name: "no command prints the usage", code: 2, wantError: usage + "\n"},
		{name: "an unknown command prints the usage", args: []string{"serve"}, code: 2, wantError: usage + "\n"},
		{name: "extra arguments print the usage", args: []string{"version", "x"}, code: 2, wantError: usage + "\n"},
		{name: "gateway without a config prints the usage", args: []string{"gateway"}, code: 2, wantError: usage + "\n"},
		{name: "gateway with an extra argument", args: []string{"gateway", "-config", "c", "x"}, code: 2, wantError: usage + "\n"},
		{name: "relay without a config prints the usage", args: []string{"relay"}, code: 2, wantError: usage + "\n"},
		{name: "check without a config prints the usage", args: []string{"runner", "-check"}, code: 2, wantError: usage + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			if code := run(context.Background(), tt.args, &out, &errOut); code != tt.code {
				t.Fatalf("run() = %d, want %d", code, tt.code)
			}
			if out.String() != tt.wantOut || errOut.String() != tt.wantError {
				t.Fatalf("stdout %q, stderr %q", out.String(), errOut.String())
			}
		})
	}
}

func TestGatewayBadFlag(t *testing.T) {
	t.Parallel()
	var errOut bytes.Buffer
	if code := run(context.Background(), []string{"gateway", "-nothing"}, io.Discard, &errOut); code != 2 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(errOut.String(), "usage:") {
		t.Errorf("stderr %q", errOut.String())
	}
}

func writeConfig(t *testing.T, listen, mode string) string {
	t.Helper()
	return writeJSON(t, map[string]any{
		"listen": listen, "stateDir": t.TempDir(),
		"kinds": map[string]any{"p": map[string]any{"server": map[string]any{"command": []string{os.Args[0]}, "env": map[string]string{testmcp.EnvVar: mode}}}},
	})
}

// writeRelayConfig writes a gateway config with a relay listener and a kind that uses the relay.
func writeRelayConfig(t *testing.T, relayListen, secretFile string) string {
	t.Helper()
	return writeJSON(t, map[string]any{
		"listen": "127.0.0.1:0", "stateDir": t.TempDir(),
		"relay":  map[string]any{"listen": relayListen, "secretFile": secretFile},
		"portal": map[string]any{"listen": "127.0.0.1:0", "trustedProxies": []string{"192.0.2.1"}},
		"kinds": map[string]any{"code": map[string]any{
			"capabilities": []string{"workspace", "relay"}, "workspace": "git", "projects": true,
			"server": map[string]any{"command": []string{os.Args[0]}, "env": map[string]string{testmcp.EnvVar: testmcp.ModeServe}},
		}},
	})
}

func writeSecret(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("a-secret-of-thirty-two-characters"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeJSON(t *testing.T, cfg map[string]any) string {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGatewayStartFailures(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"missing config": filepath.Join(t.TempDir(), "none.json"),
		"bad address":    writeConfig(t, "256.0.0.1:x", testmcp.ModeServe),
		"probe fails":    writeConfig(t, "127.0.0.1:0", testmcp.ModeBadInit),
		"relay address":  writeRelayConfig(t, "256.0.0.1:x", writeSecret(t)),
		"relay secret":   writeRelayConfig(t, "127.0.0.1:0", filepath.Join(t.TempDir(), "missing")),
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var errOut bytes.Buffer
			if code := run(context.Background(), []string{"gateway", "-config", path}, io.Discard, &errOut); code != 1 {
				t.Fatalf("code %d, stderr %s", code, errOut.String())
			}
		})
	}
}

// runGateway runs the gateway command until its log says started, then ends it. The command must exit with 0.
func runGateway(t *testing.T, config, started string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errOut := &mcptest.LogBuffer{}
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"gateway", "-config", config}, io.Discard, errOut) }()
	deadline := time.Now().Add(wait)
	for !strings.Contains(errOut.String(), started) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q: %s", started, errOut.String())
		}
		<-time.After(5 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("code %d, stderr %s", code, errOut.String())
		}
	case <-time.After(wait):
		t.Fatal("the gateway did not stop")
	}
}

func TestGatewayRunsUntilTheContextEnds(t *testing.T) {
	t.Parallel()
	runGateway(t, writeConfig(t, "127.0.0.1:0", testmcp.ModeServe), "gateway listening")
}

// serveSetup gives a config with a fake server and a listener for serve.
func serveSetup(t *testing.T) (gateway.Config, net.Listener) {
	t.Helper()
	cfg, err := gateway.LoadConfig(writeConfig(t, "127.0.0.1:0", testmcp.ModeServe))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return cfg, ln
}

func TestServeAnswersAndEndsSessions(t *testing.T) {
	t.Parallel()
	cfg, ln := serveSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, listeners{mcp: ln}, slog.New(slog.DiscardHandler)) }()
	url := "http://" + ln.Addr().String() + "/p/mcp"
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t"}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get(gateway.HeaderSession) == "" {
		t.Fatalf("initialize: %d", resp.StatusCode)
	}
	// An open GET stream must not keep the gateway from stopping.
	get, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Accept", "text/event-stream")
	get.Header.Set(gateway.HeaderSession, resp.Header.Get(gateway.HeaderSession))
	stream, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(wait):
		t.Fatal("serve did not stop")
	}
}

func TestServeReportsAListenerError(t *testing.T) {
	t.Parallel()
	cfg, ln := serveSetup(t)
	_ = ln.Close()
	if err := serve(context.Background(), cfg, listeners{mcp: ln}, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("serve on a closed listener must fail")
	}
}

func TestRelayCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	noSecret := writeJSON(t, map[string]any{"gateway": "http://127.0.0.1:1", "secretFile": filepath.Join(dir, "none"), "stateDir": dir})
	good := writeJSON(t, map[string]any{"gateway": "http://127.0.0.1:1", "secretFile": writeSecret(t), "stateDir": dir})
	for name, path := range map[string]string{"missing config": missing, "missing secret": noSecret} {
		var errOut bytes.Buffer
		if code := run(context.Background(), []string{"relay", "-config", path}, io.Discard, &errOut); code != 1 {
			t.Errorf("%s: code %d, stderr %s", name, code, errOut.String())
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var errOut mcptest.LogBuffer
	if code := run(ctx, []string{"relay", "-config", good}, io.Discard, &errOut); code != 0 {
		t.Errorf("code %d, stderr %s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "relay running") || !strings.Contains(errOut.String(), "relay stopped") {
		t.Errorf("stderr %s", errOut.String())
	}
}

func TestGatewayWithARelayListener(t *testing.T) {
	t.Parallel()
	runGateway(t, writeRelayConfig(t, "127.0.0.1:0", writeSecret(t)), "relay API listening")
}

func TestHTTPServer(t *testing.T) {
	t.Parallel()
	hs := httpServer(http.NotFoundHandler())
	if hs.ReadHeaderTimeout != headerTimeout || hs.IdleTimeout != idleTimeout || hs.ReadTimeout != 0 || hs.WriteTimeout != 0 {
		t.Errorf("timeouts: header %s, idle %s, read %s, write %s", hs.ReadHeaderTimeout, hs.IdleTimeout, hs.ReadTimeout, hs.WriteTimeout)
	}
}

func TestRunnerCommand(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "rc") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte(strings.Repeat("t", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := func(shared bool) string {
		c := map[string]any{
			"gateway": "unix:" + filepath.Join(dir, "r.sock"), "shared": true, "tokenFile": token, "stateDir": dir, "group": "g",
			"kinds": map[string]any{"a": map[string]any{"user": "u", "server": map[string]any{"command": []string{"/bin/server"}}}},
		}
		if !shared {
			c["shared"], c["gateway"], c["name"], c["insecure"] = false, "http://127.0.0.1:1", "web", true
		}
		return writeJSON(t, c)
	}
	for name, path := range map[string]string{"missing config": filepath.Join(dir, "none.json"), "config not shared": cfg(false)} {
		var errOut bytes.Buffer
		if code := run(context.Background(), []string{"runner", "-config", path}, io.Discard, &errOut); code != 1 {
			t.Errorf("%s: code %d, stderr %s", name, code, errOut.String())
		}
	}
	if code := run(context.Background(), []string{"remote-runner", "-config", cfg(true)}, io.Discard, io.Discard); code != 1 {
		t.Errorf("a shared config for a remote runner: code %d", code)
	}
	if code := run(context.Background(), []string{"runner"}, io.Discard, io.Discard); code != 2 {
		t.Errorf("no config: code %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var errOut mcptest.LogBuffer
	if code := run(ctx, []string{"runner", "-config", cfg(true)}, io.Discard, &errOut); code != 0 {
		t.Errorf("code %d, stderr %s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "runner running") || !strings.Contains(errOut.String(), "runner stopped") {
		t.Errorf("stderr %s", errOut.String())
	}
}

func TestPortalOptions(t *testing.T) {
	t.Parallel()
	cfg := gateway.Config{StateDir: t.TempDir(), Kinds: map[string]gateway.Kind{
		"a": {Capabilities: []string{"units", "shared", "records"}},
		"b": {Capabilities: []string{"store", "cache"}},
		"d": {Capabilities: []string{"workspace", "relay"}},
		"c": {},
	}}
	svc := services.New(&cfg, nil, nil)
	opt := portalOptions(&cfg, svc, slog.New(slog.DiscardHandler))
	if opt.Units == nil || opt.Cache == nil || opt.Changes == nil || opt.Records == nil || opt.Relay == nil {
		t.Errorf("options = %+v", opt)
	}
	if opt := portalOptions(&gateway.Config{StateDir: t.TempDir()}, svc, nil); opt.Units != nil || opt.Records != nil || opt.Relay != nil {
		t.Errorf("options without kinds = %+v", opt)
	}
}

func TestThePortalOfTheGatewayShowsTheDeployKeyPanel(t *testing.T) {
	t.Parallel()
	cfg, err := gateway.LoadConfig(writeRelayConfig(t, "127.0.0.1:0", writeSecret(t)))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv, side, err := prepare(t.Context(), cfg, listeners{portal: ln}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	if _, err := srv.AddProject(t.Context(), gateway.Project{Name: "fw", Kind: "code", Repo: "git@github.com:owner/fw.git"}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1/local/projects/fw", nil)
	req.RemoteAddr = "192.0.2.1:1"
	req.Header.Set("X-Forwarded-User", "owner")
	rec := httptest.NewRecorder()

	side[ln].ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Deploy key") {
		t.Errorf("the project page has no deploy key panel: %d %s", rec.Code, rec.Body)
	}
}

func TestOnlyTheInitArgumentRunsTheUnitsFirstProcess(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]bool{"init --": true, "gateway": false, "": false} {
		if got := isInit(strings.Fields(args)); got != want {
			t.Errorf("isInit(%q) = %v, want %v", args, got, want)
		}
	}
}
