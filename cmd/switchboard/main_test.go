package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

const wait = 30 * time.Second

// lockedBuffer is a buffer that two goroutines may use.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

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
	cfg := map[string]any{
		"listen": listen, "stateDir": t.TempDir(),
		"kinds": map[string]any{"p": map[string]any{"server": map[string]any{"command": []string{os.Args[0]}, "env": map[string]string{testmcp.EnvVar: mode}}}},
	}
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

func TestGatewayRunsUntilTheContextEnds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	errOut := &lockedBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"gateway", "-config", writeConfig(t, "127.0.0.1:0", testmcp.ModeServe)}, io.Discard, errOut)
	}()
	deadline := time.Now().Add(wait)
	for !strings.Contains(errOut.String(), "gateway listening") {
		if time.Now().After(deadline) {
			t.Fatalf("the gateway did not start: %s", errOut.String())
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

func TestServeAnswersAndEndsSessions(t *testing.T) {
	t.Parallel()
	cfg, err := gateway.LoadConfig(writeConfig(t, "127.0.0.1:0", testmcp.ModeServe))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, ln, slog.New(slog.DiscardHandler)) }()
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
	cfg, err := gateway.LoadConfig(writeConfig(t, "127.0.0.1:0", testmcp.ModeServe))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	if err := serve(context.Background(), cfg, ln, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("serve on a closed listener must fail")
	}
}
