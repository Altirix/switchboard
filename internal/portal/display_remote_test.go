package portal

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// remoteToken is the token of the remote runner "web" in the tests: 32 characters or more.
const remoteToken = "portal-runner-token-0123456789abcdef"

// newRemoteViewEnv makes a portal whose kind "screen" runs on the remote runner "web", with the display sidecar of
// this test binary, and whose kind "notes" runs on the gateway's host.
func newRemoteViewEnv(t *testing.T) *env {
	t.Helper()
	return newRemoteEnvWithRunner(t, remoteToken)
}

// newRemoteEnvWithRunner is newRemoteViewEnv with a runner that sends token. An empty token starts no runner.
func newRemoteEnvWithRunner(t *testing.T, token string) *env {
	t.Helper()
	dir, err := os.MkdirTemp("", "sbr") //nolint:usetesting // t.TempDir holds the test's name: too long for a socket path.
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	tokenFile := filepath.Join(dir, "token")
	must(t, os.WriteFile(tokenFile, []byte(remoteToken), 0o600))
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":` + strconv.Quote(filepath.Join(dir, "gw")) + `,
		"portal":{"listen":"z","trustedProxies":["127.0.0.1","::1/128"]},
		"kinds":{"screen":{"capabilities":["sidecars","view"],"view":{"type":"vnc","sidecar":"display","web":` + strconv.Quote(noVNC(t)) + `}},
			"notes":{` + server() + `}},
		"runners":{"listen":"127.0.0.1:0","insecure":true,"remote":{"web":{"tokenFile":` + strconv.Quote(tokenFile) + `,"kinds":["screen"]}}}}`))
	must(t, err)
	srv, err := gateway.New(cfg, gateway.Options{})
	must(t, err)
	probeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	must(t, srv.Probe(probeCtx))
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	must(t, err)
	runCtx, stop := context.WithCancel(context.Background())
	served, ran := make(chan struct{}), make(chan struct{})
	go func() {
		_ = srv.ServeRunners(runCtx, ln)
		close(served)
	}()
	if token == "" {
		close(ran)
	} else {
		runnerToken := filepath.Join(dir, "runner-token")
		must(t, os.WriteFile(runnerToken, []byte(token), 0o600))
		agent := startRemoteRunner(t, dir, ln.Addr().String(), runnerToken)
		go func() {
			_ = agent.Run(runCtx)
			close(ran)
		}()
	}
	p, err := New(t.Context(), srv, cfg, nil, Options{})
	must(t, err)
	web := httptest.NewServer(p)
	mcpSrv := httptest.NewServer(srv)
	t.Cleanup(func() {
		web.Close()
		mcpSrv.Close()
		srv.Shutdown()
		stop()
		<-ran
		<-served
	})
	return &env{t: t, cfg: cfg, srv: srv, portal: p, web: web, mcp: &mcptest.Client{T: t, Base: mcpSrv.URL, HTTP: gatewaytest.Client(mcpSrv.Client())}, state: cfg.StateDir, user: "owner"}
}

// startRemoteRunner makes the runner "web" with the kind "screen", whose units run through the fake systemd-run.
func startRemoteRunner(t *testing.T, dir, addr, tokenFile string) *remote.Agent {
	t.Helper()
	fake := filepath.Join(dir, "fake")
	must(t, os.MkdirAll(fake, 0o700))
	rc := remote.Config{
		Gateway: "http://" + addr, Name: "web", TokenFile: tokenFile, Insecure: true, StateDir: filepath.Join(dir, "rs"),
		Group: "switchboard", SystemdRun: runnertest.Link(t, fake, "systemd-run"), Systemctl: runnertest.Link(t, fake, "systemctl"),
		Kinds: map[string]remote.Kind{"screen": {
			User:   "screen",
			Server: remote.Command{Command: []string{os.Args[0]}, Env: map[string]string{testmcp.EnvVar: testmcp.ModeServe}},
			Sidecars: map[string]runner.Sidecar{"display": {
				Command: []string{os.Args[0]},
				Env:     map[string]string{testmcp.EnvVar: testmcp.ModeDisplay, testmcp.SocketVar: "{sidecar.display.socket}"},
			}},
		}},
	}
	b, err := json.Marshal(rc)
	must(t, err)
	rc, err = remote.ParseConfig(b)
	must(t, err)
	a, err := remote.New(rc, "test", nil)
	must(t, err)
	a.Retry = 20 * time.Millisecond
	return a
}

// openRemoteScreen opens a session of the kind screen once its runner is ready, and starts its server and sidecar.
func openRemoteScreen(e *env) string {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, h, _ := e.mcp.Post("screen", "", "", mcptest.InitBody)
		if status == http.StatusOK {
			sid := h.Get("Mcp-Session-Id")
			e.mcp.OK("screen", sid, "echo", `{"text":"hi"}`)
			return sid
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("the remote kind is not ready: %d", status)
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-e.t.Context().Done():
			e.t.Fatal("test ended")
		}
	}
}

func TestRemoteSessionDisplayCarriesTheWebSocketOverTheRunner(t *testing.T) {
	t.Parallel()
	e := newRemoteViewEnv(t)
	sid := openRemoteScreen(e)

	status, _, _, conn := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", e.web.URL)

	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade = %d", status)
	}
	r := bufio.NewReader(conn)
	if line, err := r.ReadString('\n'); err != nil || line != "cookie= user=\n" {
		t.Errorf("the sidecar got %q, %v: want no cookie and no user", line, err)
	}
	_, err := conn.Write([]byte("ping"))
	must(t, err)
	got := make([]byte, 4)
	if _, err := io.ReadFull(r, got); err != nil || string(got) != "ping" {
		t.Errorf("echo = %q, %v", got, err)
	}
}

func TestRemoteSessionDisplayRefusesAWebSocketFromAnotherSite(t *testing.T) {
	t.Parallel()
	e := newRemoteViewEnv(t)
	sid := openRemoteScreen(e)

	status, _, _, _ := upgrade(e, "/local/views/screen/"+sid+"/display/websockify", "https://evil.example")

	if status != http.StatusForbidden {
		t.Errorf("upgrade = %d, want 403", status)
	}
}

func must(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatal(err)
	}
}

func TestKindsPageShowsWhereEachKindRuns(t *testing.T) {
	t.Parallel()
	e := newRemoteViewEnv(t)

	page := e.get("/local/kinds", http.StatusOK)

	contains(t, page, `<td data-label="Runs on">Runner web</td>`, `<td data-label="Runs on"><span class="muted">local</span></td>`)
}

func TestHostsPageShowsEachRemoteRunnerWithItsSessions(t *testing.T) {
	t.Parallel()
	e := newRemoteViewEnv(t)
	openRemoteScreen(e)

	page := e.get("/hosts", http.StatusOK)

	contains(t, page, "Remote runners", `<strong>web</strong>`, `<td data-label="Kinds">screen</td>`,
		`<td data-label="Sessions">1</td>`, `<td data-label="Version" class="mono">test</td>`, "Connected")
}

func TestHostsPageShowsARunnerThatIsNotConnected(t *testing.T) {
	t.Parallel()
	e := newRemoteEnvWithRunner(t, "")

	page := e.get("/hosts", http.StatusOK)

	contains(t, page, `<strong>web</strong>`, "Not connected")
}

func TestHostsPageShowsWhyARunnerWasRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnvWithRunner(t, strings.Repeat("w", len(remoteToken)))

	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(e.get("/hosts", http.StatusOK), "Refused") {
		if time.Now().After(deadline) {
			t.Fatal("the Hosts page does not show the refusal")
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-t.Context().Done():
		}
	}

	contains(t, e.get("/hosts", http.StatusOK), "wrong token")
}
