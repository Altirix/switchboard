// Command portaldemo runs a gateway and its portal with demo data, for the browser checks of ci/e2e: Playwright with
// axe on each page, and Lighthouse (docs/developer-guide.md, section 11). The data is in a temporary state folder.
//
//	portaldemo [-listen 127.0.0.1:8413] [-fixed]
//
// With -fixed, two runs show the same pages, for the pictures of make design-review (design/README.md): the clock
// stands at a fixed time, session ids count up, the peer lab2 and the display listen on the two ports after the portal, the state
// folder has a fixed name in the temporary folder, and each server uses a fixed amount of memory and CPU.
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/cap/services"
	"github.com/Altirix/switchboard/internal/state"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/portal"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// display is the stand-in for a browser kind's noVNC page.
//
//go:embed display.html
var display []byte

// displayScript is the script of the page when it is a sidecar's display.
//
//go:embed display.js
var displayScript []byte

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
	fixed := f.Bool("fixed", false, "the same pages on each run: a fixed clock, ids, ports, folder and use")
	if err := f.Parse(args); err != nil {
		return 2
	}
	if err := run(ctx, demo{listen: *listen, fixed: *fixed}, func(addr string) { fmt.Fprintf(stdout, "portal ready on http://%s\n", addr) }); err != nil {
		fmt.Fprintln(stderr, "portaldemo:", err)
		return 1
	}
	return 0
}

// demo is how the demo runs: the portal's address, and whether its pages are the same on each run.
type demo struct {
	listen string
	fixed  bool
}

// fixedNow is the time of the clock of a fixed demo.
var fixedNow = time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)

// stateDir makes the demo's state folder: a new temporary folder, or for a fixed demo, a folder of a fixed name.
// The port of the portal is in the name, so fixed demos on other ports do not share one.
func (d demo) stateDir() (string, error) {
	if !d.fixed {
		return os.MkdirTemp("", "portaldemo-")
	}
	_, port, err := net.SplitHostPort(d.listen)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(os.TempDir(), "switchboard-portaldemo-"+port)
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	return dir, os.Mkdir(dir, 0o700)
}

// near is the address of a helper server: any free port, or for a fixed demo, the port of the portal plus offset.
func (d demo) near(offset int) (string, error) {
	if !d.fixed {
		return "127.0.0.1:0", nil
	}
	host, port, err := net.SplitHostPort(d.listen)
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(port)
	if err != nil || n == 0 {
		return "", fmt.Errorf("a fixed demo needs a fixed port, not %q", d.listen)
	}
	return net.JoinHostPort(host, strconv.Itoa(n+offset)), nil
}

// options are the gateway options of the demo. A fixed demo counts its session ids up, and each server uses 48 MiB
// and a twentieth of a core.
func (d demo) options(log *slog.Logger, clock *demoClock, st *state.Store, svc *services.Services) gateway.Options {
	o := svc.Options(gateway.Options{Log: log, Now: clock.Now, State: st})
	if d.fixed {
		var n atomic.Int64
		o.NewID = func() string { return fmt.Sprintf("DEMO%022d", n.Add(1)) }
		o.Usage = func(*child.Process) (child.Usage, error) {
			return child.Usage{Memory: 48 << 20, CPU: clock.Now().Sub(fixedNow.Add(-48*time.Hour)) / 20}, nil
		}
	}
	return o
}

// run serves the demo until ctx ends. It calls ready with the portal's address once the demo data is in.
func run(ctx context.Context, d demo, ready func(addr string)) error {
	// run returns once its servers are closed, so that a next run can listen on the same ports.
	var servers sync.WaitGroup
	defer servers.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	state, err := d.stateDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(state) }()
	self, err := selfCommand()
	if err != nil {
		return err
	}
	screenAt, err := d.near(2)
	if err != nil {
		return err
	}
	screen, err := serve(ctx, &servers, screenAt, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(display)
	}))
	if err != nil {
		return err
	}
	files := filepath.Join(state, "display")
	if err := writeDisplay(files); err != nil {
		return err
	}
	// The remote runner "cloud" of the kind sandbox never connects: the Hosts page shows it as not connected.
	if err := os.WriteFile(filepath.Join(state, "runner-cloud"), []byte("a-demo-runner-token-of-enough-characters\n"), 0o600); err != nil {
		return err
	}
	cfg, err := gateway.ParseConfig([]byte(config(state, self, d.listen, "http://"+screen+"/vnc.html", files)))
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	peer, err := d.near(1)
	if err != nil {
		return err
	}
	if cfg.Portal.Peers, err = demoPeers(ctx, &servers, state, self, peer, log); err != nil {
		return err
	}
	// The flows add the host lab4 with the token file "lab4" of the hub's token folder.
	if err := os.MkdirAll(cfg.Portal.HostTokenDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(cfg.Portal.HostTokenDir, "lab4"), []byte("a-demo-token-of-enough-characters\n"), 0o600); err != nil {
		return err
	}
	metrics, err := serve(ctx, &servers, "127.0.0.1:0", demoMetrics())
	if err != nil {
		return err
	}
	cfg.Portal.Endpoints = &gateway.PortalEndpoints{
		MetricsURL: "http://" + metrics, DashboardURL: "https://dashboards.example/d/mcp?var-target={target}",
		CallsQuery: "demo_calls", ErrorsQuery: "demo_errors",
	}
	clock := &demoClock{fixed: d.fixed}
	st, err := gateway.OpenState(cfg.StateDir)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	svc := services.New(&cfg, st, log)
	srv, err := gateway.New(cfg, d.options(log, clock, st, svc))
	if err != nil {
		return err
	}
	defer srv.Shutdown()
	if err := srv.Probe(ctx); err != nil {
		return err
	}
	pt, err := portal.New(ctx, srv, cfg, svc.Samples, portal.Options{Log: log, Units: svc.Units, Version: demoVersion, Now: clock.Now})
	if err != nil {
		return err
	}
	mcp, err := serve(ctx, &servers, "127.0.0.1:0", srv)
	if err != nil {
		return err
	}
	web, err := serve(ctx, &servers, d.listen, pt)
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

// writeDisplay writes the files of a sidecar's display to the folder web: the stand-in page, with its script.
func writeDisplay(web string) error {
	if err := os.MkdirAll(web, 0o700); err != nil {
		return err
	}
	page := bytes.Replace(display, []byte("</body>"), []byte(`<script type="module" src="display.js"></script></body>`), 1)
	if err := os.WriteFile(filepath.Join(web, "vnc.html"), page, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(web, "display.js"), displayScript, 0o600)
}

// demoVersion is the version that the demo's gateways report.
const demoVersion = "0.3.0"

// demoPeers starts a peer gateway, "lab2", whose hub is the demo, with its portal on listen. It gives the demo's
// peers: lab2, and "lab3", which never answers.
func demoPeers(ctx context.Context, servers *sync.WaitGroup, state, self, listen string, log *slog.Logger) (map[string]gateway.PortalPeer, error) {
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
	pt, err := portal.New(ctx, srv, cfg, nil, portal.Options{Log: log, Version: demoVersion})
	if err != nil {
		return nil, err
	}
	web, err := serve(ctx, servers, listen, pt)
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

// config is the gateway config of the demo: a scratch kind with samples and a second endpoint, a git kind with units
// that holds data, a kind with a view at the display address, a kind with a display for each session in a sidecar, and a kind on the
// remote runner "cloud". Two profiles let a scope show the rule of web and data.
func config(state, self, listen, display, web string) string {
	server := fmt.Sprintf(`"server":{"command":[%q],"env":{%q:"serve"}}`, self, testmcp.EnvVar)
	return fmt.Sprintf(`{"listen":"127.0.0.1:0","stateDir":%q,
		"portal":{"listen":%q,"trustedProxies":["127.0.0.1"],"mcpBase":"https://edge.example/local",
			"profiles":{"web":{"description":"Fetch web pages","paths":["/web/"],"web":true},"docs":{"description":"Datasheets","paths":["/docs/"]}}},
		"kinds":{
			"firmware":{"capabilities":["workspace","store"],"projects":true,"endpoints":{"cli":{"tools":{"allow":["whoami"]}}},%s},
			"boards":{"capabilities":["workspace","store","units","view"],"workspace":"git","projects":true,"data":true,
				"units":{"samples":{"paths":["notes/{sha8}/"]}},
				"view":{"type":"render","command":[%q,"{src}","{out}"],"env":{%q:"1"}},%s},
			"browser":{"capabilities":["view"],"view":{"type":"vnc","url":%q},%s},
			"screen":{"capabilities":["sidecars","view"],"view":{"type":"vnc","sidecar":"display","web":%q},
				"sidecars":{"display":{"command":[%q],"env":{%q:%q,%q:"{sidecar.display.socket}"}}},%s},
			"notes":{%s},
			"sandbox":{}},
		"runners":{"listen":"127.0.0.1:0","insecure":true,
			"remote":{"cloud":{"tokenFile":%q,"kinds":["sandbox"]}}}}`, state, listen, server, self, renderEnv, server, display, server,
		web, self, testmcp.EnvVar, testmcp.ModeDisplay, testmcp.SocketVar, server, server, filepath.Join(state, "runner-cloud"))
}

// selfCommand is how the demo runs itself as a fake server. /proc/self/exe is the same on each Linux host, so the
// Kinds page shows the same command on each run. Without /proc, it is the program's own path.
func selfCommand() (string, error) {
	const proc = "/proc/self/exe"
	if _, err := os.Stat(proc); err == nil {
		return proc, nil
	}
	return os.Executable()
}

// serve serves h on addr until ctx ends. servers is done when the server is closed.
func serve(ctx context.Context, servers *sync.WaitGroup, addr string, h http.Handler) (string, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	servers.Go(func() { _ = hs.Serve(ln) })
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
		url := mcp + "/" + project + "/mcp"
		if project == "mainboard" {
			url += "?branch=" + boardBranch // The session writes the branch that the render view shows.
		}
		if err := session(ctx, url, project == "mainboard"); err != nil {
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

// demoClock is the real time, or fixedNow in a fixed demo, unless the demo has set another to fill the history.
type demoClock struct {
	mu    sync.Mutex
	at    time.Time
	fixed bool
}

func (c *demoClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case !c.at.IsZero():
		return c.at
	case c.fixed:
		return fixedNow
	}
	return time.Now()
}

func (c *demoClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = t
}

// history fills the last 24 hours of the Resources page: a sample each 10 minutes, and a drain 3 hours ago.
func history(srv *gateway.Server, clock *demoClock) {
	now := clock.Now()
	for t := now.Add(-24 * time.Hour); t.Before(now); t = t.Add(10 * time.Minute) {
		clock.set(t)
		srv.Sample()
	}
	srv.Audit(gateway.AuditEntry{Time: now.Add(-3 * time.Hour), Actor: "owner", Action: "drain", Target: "local"})
	clock.set(time.Time{})
	srv.Sample()
}
