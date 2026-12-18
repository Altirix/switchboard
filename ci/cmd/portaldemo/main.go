// Command portaldemo runs a gateway and its portal with demo data, for the browser checks of ci/e2e: Playwright with
// axe on each page, and Lighthouse (docs/developer-guide.md, section 11). The data is in a temporary state folder.
//
//	portaldemo [-listen 127.0.0.1:8413]
//
// The portal trusts 127.0.0.1 as its edge, so a browser on the same host sends X-Forwarded-User itself. The fake MCP
// server of the tests (internal/testmcp) is this same binary, started as a child.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	storecap "github.com/Altirix/switchboard/internal/cap/store"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/portal"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// display is the stand-in for a browser kind's noVNC page.
//
//go:embed display.html
var display []byte

func main() {
	renderIfChild()
	testmcp.MainIfChild()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// cli parses the flags and runs the demo until ctx ends. It gives the exit code.
func cli(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	f := flag.NewFlagSet("portaldemo", flag.ContinueOnError)
	f.SetOutput(stderr)
	listen := f.String("listen", "127.0.0.1:8413", "address of the portal")
	if err := f.Parse(args); err != nil {
		return 2
	}
	if err := run(ctx, *listen, func(addr string) { fmt.Fprintf(stdout, "portal ready on http://%s\n", addr) }); err != nil {
		fmt.Fprintln(stderr, "portaldemo:", err)
		return 1
	}
	return 0
}

// run serves the demo until ctx ends. It calls ready with the portal's address once the demo data is in.
func run(ctx context.Context, listen string, ready func(addr string)) error {
	state, err := os.MkdirTemp("", "portaldemo-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(state) }()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	screen, err := serve(ctx, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(display)
	}))
	if err != nil {
		return err
	}
	cfg, err := gateway.ParseConfig([]byte(config(state, self, listen, "http://"+screen+"/vnc.html")))
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if cfg.Portal.Peers, err = demoPeers(ctx, state, self, log); err != nil {
		return err
	}
	// The flows add the host lab4 with the token file "lab4" of the hub's token folder.
	if err := os.MkdirAll(cfg.Portal.HostTokenDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(cfg.Portal.HostTokenDir, "lab4"), []byte("a-demo-token-of-enough-characters\n"), 0o600); err != nil {
		return err
	}
	metrics, err := serve(ctx, "127.0.0.1:0", demoMetrics())
	if err != nil {
		return err
	}
	cfg.Portal.Endpoints = &gateway.PortalEndpoints{
		MetricsURL: "http://" + metrics, DashboardURL: "https://dashboards.example/d/mcp?var-target={target}",
		CallsQuery: "demo_calls", ErrorsQuery: "demo_errors",
	}
	clock := &demoClock{}
	srv, err := gateway.New(cfg, gateway.Options{Log: log, Now: clock.Now, Capabilities: map[string]gateway.Factory{
		workspace.Name: workspace.New, storecap.Name: storecap.New, unitscap.Name: unitscap.New,
	}})
	if err != nil {
		return err
	}
	defer srv.Shutdown()
	if err := srv.Probe(ctx); err != nil {
		return err
	}
	pt, err := portal.New(srv, cfg, storecap.Open(&cfg), portal.Options{Log: log, Units: unitscap.Open(&cfg), Version: demoVersion})
	if err != nil {
		return err
	}
	mcp, err := serve(ctx, "127.0.0.1:0", srv)
	if err != nil {
		return err
	}
	web, err := serve(ctx, listen, pt)
	if err != nil {
		return err
	}
	if err := seed(ctx, state, "http://"+web, "http://"+mcp); err != nil {
		return err
	}
	history(srv, clock)
	pt.PollPeers(ctx)
	ready(web)
	<-ctx.Done()
	return nil
}

// demoVersion is the version that the demo's gateways report.
const demoVersion = "0.3.0"

// demoPeers starts a peer gateway, "lab2", whose hub is the demo. It gives the demo's peers: lab2, and "lab3", which
// never answers.
func demoPeers(ctx context.Context, state, self string, log *slog.Logger) (map[string]gateway.PortalPeer, error) {
	token := filepath.Join(state, "hub-token")
	if err := os.WriteFile(token, []byte("a-demo-token-of-enough-characters"), 0o600); err != nil {
		return nil, err
	}
	cfg, err := gateway.ParseConfig(fmt.Appendf(nil, `{"listen":"127.0.0.1:0","stateDir":%q,
		"portal":{"listen":"127.0.0.1:0","trustedProxies":["127.0.0.1"],"host":"lab2","hub":{"address":"127.0.0.1","tokenFile":%q}},
		"kinds":{"browser":{"server":{"command":[%q],"env":{%q:"serve"}}}}}`, filepath.Join(state, "lab2"), token, self, testmcp.EnvVar))
	if err != nil {
		return nil, err
	}
	srv, err := gateway.New(cfg, gateway.Options{Log: log})
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, srv.Shutdown)
	if err := srv.Probe(ctx); err != nil {
		return nil, err
	}
	pt, err := portal.New(srv, cfg, nil, portal.Options{Log: log, Version: demoVersion})
	if err != nil {
		return nil, err
	}
	web, err := serve(ctx, "127.0.0.1:0", pt)
	if err != nil {
		return nil, err
	}
	// Port 9 is the discard service, which no host runs: lab3 never answers.
	return map[string]gateway.PortalPeer{
		"lab2": {URL: "http://" + web, TokenFile: token},
		"lab3": {URL: "http://127.0.0.1:9", TokenFile: token},
	}, nil
}

// demoMetrics is a metrics store with the probe results of a few endpoints, one of them down.
func demoMetrics() http.Handler {
	type row struct {
		target, profile, up, tools, seconds, calls, errors string
	}
	rows := []row{
		{"fetch", "web", "1", "1", "0.21", "42", "0"},
		{"controller", "hw", "1", "12", "0.44", "130", "3"},
		{"searxng", "web", "1", "2", "0.35", "17", "0"},
		{"parts-search", "hw", "0", "", "", "0", ""},
	}
	pick := map[string]func(row) (string, string){
		"mcp_probe_up":      func(r row) (string, string) { return `,"profile":"` + r.profile + `"`, r.up },
		"mcp_probe_tools":   func(r row) (string, string) { return "", r.tools },
		"mcp_probe_seconds": func(r row) (string, string) { return "", r.seconds },
		"demo_calls":        func(r row) (string, string) { return "", r.calls },
		"demo_errors":       func(r row) (string, string) { return "", r.errors },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := pick[r.URL.Query().Get("query")]
		if !ok {
			_, _ = w.Write([]byte(`{"status":"error","error":"unknown query"}`))
			return
		}
		var out []string
		for _, row := range rows {
			if labels, v := f(row); v != "" {
				out = append(out, fmt.Sprintf(`{"metric":{"target":%q%s},"value":[0,%q]}`, row.target, labels, v))
			}
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, strings.Join(out, ","))
	})
}

// config is the gateway config of the demo: a scratch kind with samples and a second endpoint, a git kind with units, a
// kind with a view at the display address, and a kind with a display for each session.
func config(state, self, listen, display string) string {
	server := fmt.Sprintf(`"server":{"command":[%q],"env":{%q:"serve"}}`, self, testmcp.EnvVar)
	return fmt.Sprintf(`{"listen":"127.0.0.1:0","stateDir":%q,
		"portal":{"listen":%q,"trustedProxies":["127.0.0.1"],"mcpBase":"https://edge.example/local"},
		"kinds":{
			"firmware":{"capabilities":["workspace","store"],"projects":true,"endpoints":{"cli":{"tools":{"allow":["whoami"]}}},%s},
			"boards":{"capabilities":["workspace","store","units","view"],"workspace":"git","projects":true,
				"units":{"samples":{"paths":["notes/{sha8}/"]}},
				"view":{"type":"render","command":[%q,"{src}","{out}"],"env":{%q:"1"}},%s},
			"browser":{"capabilities":["view"],"view":{"type":"vnc","url":%q},%s},
			"screen":{"capabilities":["view"],"view":{"type":"vnc","url":%q},%s},
			"notes":{%s}}}`, state, listen, server, self, renderEnv, server, display, server, display+"?session={session}", server, server)
}

func serve(ctx context.Context, addr string, h http.Handler) (string, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	context.AfterFunc(ctx, func() { _ = hs.Close() })
	return ln.Addr().String(), nil
}

// seed adds the demo data through the portal API and the MCP endpoint, as an owner and an agent would.
func seed(ctx context.Context, state, web, mcp string) error {
	steps := []struct{ method, url, body string }{
		{http.MethodPost, web + "/api/v1/projects", `{"name":"controller","kind":"firmware"}`},
		{http.MethodPost, web + "/api/v1/projects", `{"name":"mainboard","kind":"boards"}`},
		{http.MethodPut, web + "/api/v1/projects/controller/samples/firmware-1.2.bin", "firmware image"},
		{http.MethodPut, web + "/api/v1/projects/mainboard/samples/scope-capture.csv", "t,v\n0,1\n"},
	}
	for _, s := range steps {
		if _, err := send(ctx, s.method, s.url, s.body, map[string]string{
			portal.HeaderUser: "owner", portal.HeaderRequest: "1", "Content-Type": "application/json",
		}); err != nil {
			return err
		}
	}
	commits, err := seedBoard(ctx, workspace.CacheDir(gateway.ProjectDir(state, "mainboard")))
	if err != nil {
		return err
	}
	if err := renderBoard(ctx, web, "mainboard", commits); err != nil {
		return err
	}
	for _, project := range []string{"controller", "controller/cli", "mainboard", "browser", "screen"} {
		if err := session(ctx, mcp+"/"+project+"/mcp", project == "mainboard"); err != nil {
			return err
		}
	}
	return nil
}

// session opens an MCP session, calls a tool so that it binds, and on a project with units claims one.
func session(ctx context.Context, url string, claim bool) error {
	h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	header, err := send(ctx, http.MethodPost, url, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"Demo Agent","version":"1"}}}`, h)
	if err != nil {
		return err
	}
	h[gateway.HeaderSession] = header.Get(gateway.HeaderSession)
	calls := []string{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`}
	if claim {
		calls = append(calls, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"claim_unit","arguments":{"unit":"sample:scope-capture.csv"}}}`)
	}
	for _, c := range calls {
		if _, err := send(ctx, http.MethodPost, url, c, h); err != nil {
			return err
		}
	}
	return nil
}

// send sends one request and gives the response's header. A status of 300 or more, or a JSON-RPC error, fails it.
func send(ctx context.Context, method, url, body string, header map[string]string) (http.Header, error) {
	h, _, err := request(ctx, method, url, body, header)
	return h, err
}

// request is send, and gives the response's body too.
func request(ctx context.Context, method, url, body string, header map[string]string) (http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 || bytes.Contains(b, []byte(`"isError":true`)) || bytes.Contains(b, []byte(`"error":`)) {
		return nil, nil, fmt.Errorf("%s %s: %d %s", method, filepath.Base(url), resp.StatusCode, b)
	}
	return resp.Header, b, nil
}

// demoClock is the real time, unless the demo has set another to fill the history.
type demoClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *demoClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() {
		return time.Now()
	}
	return c.at
}

func (c *demoClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = t
}

// history fills the last 24 hours of the Resources page: a sample each 10 minutes, and a drain 3 hours ago.
func history(srv *gateway.Server, clock *demoClock) {
	now := time.Now()
	for t := now.Add(-24 * time.Hour); t.Before(now); t = t.Add(10 * time.Minute) {
		clock.set(t)
		srv.Sample()
	}
	srv.Audit(gateway.AuditEntry{Time: now.Add(-3 * time.Hour), Actor: "owner", Action: "drain", Target: "local"})
	clock.set(time.Time{})
	srv.Sample()
}
