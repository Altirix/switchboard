// Command extauthz checks the hub's scope check behind a real edge: nginx, or agentgateway with its HTTP extAuthz
// policy, as docs/gateway.md, section 10.4, shows them. It takes the nginx config from that page. It runs a stub
// identity provider that knows a few tokens, the check of internal/authz, and a stub upstream that records the headers
// that reach it. Then it sends requests through the edge. It fails when an answer, a scope or a user is wrong, or when a
// header that an agent forged or its token gets through.
//
//	extauthz -nginx <path of the nginx binary> [-docs docs/gateway.md]
//	extauthz -agentgateway <path of the agentgateway binary>
//
// make extauthz runs both, with the pinned agentgateway release (docs/developer-guide.md, section 8).
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/authz"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/state"
)

const (
	issuer   = "https://idp.example"
	audience = "switchboard"
)

func main() { os.Exit(mainCode(os.Args[1:])) }

func mainCode(args []string) int {
	fs := flag.NewFlagSet("extauthz", flag.ContinueOnError)
	agentgateway := fs.String("agentgateway", "", "the agentgateway binary")
	nginx := fs.String("nginx", "", "the nginx binary")
	docs := fs.String("docs", "docs/gateway.md", "the page with the nginx example")
	if err := fs.Parse(args); err != nil || (*agentgateway == "") == (*nginx == "") {
		fmt.Fprintln(os.Stderr, "usage: extauthz -nginx <path> [-docs <page>] | -agentgateway <path>")
		return 2
	}
	e := agentgatewayEdge(*agentgateway)
	if *nginx != "" {
		page, err := readFile(*docs)
		if err != nil {
			fmt.Fprintln(os.Stderr, "extauthz:", err)
			return 1
		}
		e = nginxEdge(*nginx, string(page))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := run(ctx, e, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "extauthz:", err)
		return 1
	}
	return 0
}

// edge is a program that asks the check about each request.
type edge struct {
	bin  string
	args func(cfg string) []string
	// config is the edge's config. ports are free addresses: the first is the edge's, the third answers 200 when it is ready.
	config func(ports []string, checkAddr, upAddr string) (string, error)
	// answersForCheck means that the edge gives an answer of its own when the check cannot decide: 429, 503 or none.
	answersForCheck bool
}

func agentgatewayEdge(bin string) edge {
	return edge{bin: bin, args: func(cfg string) []string { return []string{"-f", cfg} }, config: agentgatewayConfig}
}

// nginxEdge is nginx with the example of the page docs.
func nginxEdge(bin, docs string) edge {
	return edge{
		bin: bin, answersForCheck: true,
		args: func(cfg string) []string { return []string{"-e", "stderr", "-p", filepath.Dir(cfg), "-c", cfg} },
		config: func(ports []string, checkAddr, upAddr string) (string, error) {
			return nginxConfig(docs, ports, checkAddr, upAddr)
		},
	}
}

// hosts is a hub with the project app at /lab and the project other.
type hosts struct{}

func (hosts) Self() string    { return "hub" }
func (hosts) Peers() []string { return nil }
func (hosts) Facts(string) authz.Facts {
	return authz.Facts{Known: true, Prefix: "/lab", Projects: map[string]authz.Project{"app": {Kind: "code"}, "other": {Kind: "code"}}}
}

// recorder is the stub upstream. It keeps the headers of each request, by path, with or without the prefix.
type recorder struct {
	mu   sync.Mutex
	seen map[string]http.Header
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec.mu.Lock()
	rec.seen[strings.TrimPrefix(r.URL.Path, "/lab")] = r.Header.Clone()
	rec.mu.Unlock()
	_, _ = w.Write([]byte("upstream\n"))
}

func (rec *recorder) take(path string) (http.Header, bool) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	h, ok := rec.seen[path]
	delete(rec.seen, path)
	return h, ok
}

func run(ctx context.Context, e edge, out io.Writer) error {
	dir, err := os.MkdirTemp("", "extauthz-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	idpAddr, stopIDP, err := serve(ctx, http.HandlerFunc(introspect))
	if err != nil {
		return err
	}
	defer stopIDP()
	check, key, err := newCheck(ctx, dir, "http://"+idpAddr)
	if err != nil {
		return err
	}
	rec := &recorder{seen: map[string]http.Header{}}
	checkAddr, stopCheck, err := serve(ctx, check)
	if err != nil {
		return err
	}
	defer stopCheck()
	upAddr, stopUp, err := serve(ctx, rec)
	if err != nil {
		return err
	}
	defer stopUp()

	ports, err := freePorts(ctx, 4)
	if err != nil {
		return err
	}
	text, err := e.config(ports, checkAddr, upAddr)
	if err != nil {
		return err
	}
	cfg := filepath.Join(dir, "edge.conf")
	if err := os.WriteFile(cfg, []byte(text), 0o600); err != nil {
		return err
	}
	cmd := guard.Command(ctx, []string{"PATH=/usr/bin:/bin"}, e.bin, e.args(cfg)...)
	logFile, err := os.CreateTemp(dir, "edge-*.log")
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	addr := "http://" + ports[0]
	if err := waitReady(ctx, "http://"+ports[2]+"/healthz/ready"); err != nil {
		return errors.Join(err, showLog(dir, logFile.Name(), out))
	}

	failures := cases(ctx, addr, key, rec)
	if e.answersForCheck {
		failures = append(failures, noDecision(ctx, addr, stopCheck)...)
	}
	for _, f := range failures {
		_, _ = fmt.Fprintln(out, "FAIL:", f)
	}
	if len(failures) > 0 {
		return errors.Join(fmt.Errorf("%d cases failed", len(failures)), showLog(dir, logFile.Name(), out))
	}
	_, _ = fmt.Fprintln(out, "extauthz: every case passed")
	return nil
}

// tokens are the tokens of the stub identity provider, with what it answers about each.
var tokens = map[string]string{
	"alice":        `{"active":true,"iss":"` + issuer + `","aud":"` + audience + `","sub":"alice","scope":"openid sb"}`,
	"no-sb":        `{"active":true,"iss":"` + issuer + `","aud":"` + audience + `","sub":"alice","scope":"openid"}`,
	"other-client": `{"active":true,"iss":"` + issuer + `","aud":"other","sub":"alice","scope":"openid sb"}`,
}

// introspect is the token introspection of the stub identity provider (RFC 7662). It breaks on the token "broken".
func introspect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	token := r.PostFormValue("token")
	if token == "broken" {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	answer, ok := tokens[token]
	if !ok {
		answer = `{"active":false}`
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, answer)
}

// newCheck makes the hub's check with two scopes: s holds app for alice, t holds other for bob. It gives the key of s.
func newCheck(ctx context.Context, dir, idp string) (*authz.Authz, string, error) {
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, "", err
	}
	az, err := authz.Open(ctx, st, dir, authz.Config{
		Hosts: hosts{}, Now: time.Now, Identity: &authz.Identity{
			URL: idp, Issuer: issuer, Audience: audience, Scope: "sb", Client: http.DefaultClient, Log: slog.Default(),
		},
	})
	if err != nil {
		return nil, "", err
	}
	var key string
	for name, c := range map[string]struct{ project, user string }{"s": {"app", "alice"}, "t": {"other", "bob"}} {
		k, err := az.Create(ctx, name, []authz.Member{{Host: "hub", Project: c.project}}, nil)
		if err != nil {
			return nil, "", err
		}
		if name == "s" {
			key = k
		}
		users := []string{c.user}
		if _, err := az.Update(ctx, name, authz.Edit{Users: &users}); err != nil {
			return nil, "", err
		}
	}
	return az, key, nil
}

// nginxExample finds the nginx blocks of the page.
var nginxExample = regexp.MustCompile("(?s)```nginx\n(.*?)```")

// nginxConfig is the nginx example of docs/gateway.md, section 10.4, on loopback ports.
func nginxConfig(docs string, ports []string, checkAddr, upAddr string) (string, error) {
	blocks := nginxExample.FindAllStringSubmatch(docs, -1)
	if len(blocks) != 2 {
		return "", fmt.Errorf("the page has %d nginx blocks, want one for http and one for server", len(blocks))
	}
	example := strings.NewReplacer("192.0.2.10:8411", upAddr, "192.0.2.10:8413", checkAddr)
	return fmt.Sprintf(`daemon off;
master_process off;
pid nginx.pid;
error_log stderr;
events {}
http {
access_log off;
client_body_temp_path body;
proxy_temp_path proxy;
fastcgi_temp_path fastcgi;
uwsgi_temp_path uwsgi;
scgi_temp_path scgi;
%s
server { listen %s; location / { return 200; } }
server { listen %s;
%s
}
}
`, example.Replace(blocks[0][1]), ports[2], ports[0], example.Replace(blocks[1][1])), nil
}

// agentgatewayConfig is the agentgateway config of docs/gateway.md, section 10.4, on loopback ports.
func agentgatewayConfig(ports []string, checkAddr, upAddr string) (string, error) {
	host := func(addr string) string { h, _, _ := net.SplitHostPort(addr); return h }
	port := func(addr string) string { _, p, _ := net.SplitHostPort(addr); return p }
	return fmt.Sprintf(`config:
  adminAddr: %[1]s
  readinessAddr: %[2]s
  statsAddr: %[3]s
gateways:
  default:
    bindAddress: %[4]s
    port: %[5]s
routes:
- policies:
    extAuthz:
      host: %[6]s
      protocol:
        http:
          path: '"/_scope/check"'
          addRequestHeaders:
            x-original-uri: request.path
          includeResponseHeaders:
          - x-switchboard-scope
          - x-switchboard-user
    requestHeaderModifier:
      remove:
      - authorization
  backends:
  - host: %[7]s
`, ports[1], ports[2], ports[3], host(ports[0]), port(ports[0]), checkAddr, upAddr), nil
}

// cases sends each request through the edge, and gives what went wrong. key is the key of the scope s.
func cases(ctx context.Context, edge, key string, rec *recorder) []string {
	var fails []string
	for _, c := range []struct {
		name    string
		path    string
		headers map[string]string
		status  int
		// scope and user are what the upstream must get. An empty user may also be no header at all.
		scope, user string
	}{
		{"alice opens her scope", "/lab/app/mcp", map[string]string{"Authorization": "Bearer alice"}, 200, "s", "alice"},
		{"forged headers are replaced", "/lab/app/mcp", map[string]string{
			"Authorization": "Bearer alice", gateway.HeaderAgentUser: "mallory", gateway.HeaderScope: "t",
		}, 200, "s", "alice"},
		{"a key opens its scope and names no user", "/lab/app/mcp", map[string]string{
			"Authorization": "Bearer " + key, gateway.HeaderAgentUser: "mallory", gateway.HeaderScope: "t",
		}, 200, "s", ""},
		{"alice cannot open bob's project", "/lab/other/mcp", map[string]string{"Authorization": "Bearer alice"}, 403, "", ""},
		{"no token", "/lab/app/mcp", nil, 401, "", ""},
		{"a token without sb", "/lab/app/mcp", map[string]string{"Authorization": "Bearer no-sb"}, 401, "", ""},
		{"a token of another audience", "/lab/app/mcp", map[string]string{"Authorization": "Bearer other-client"}, 401, "", ""},
		{"an unknown token", "/lab/app/mcp", map[string]string{"Authorization": "Bearer unknown"}, 401, "", ""},
		{"a forged user without a token", "/lab/app/mcp", map[string]string{gateway.HeaderAgentUser: "alice", gateway.HeaderScope: "s"}, 401, "", ""},
	} {
		status, challenges, err := get(ctx, edge+c.path, c.headers)
		got, reached := rec.take(strings.TrimPrefix(c.path, "/lab"))
		switch {
		case err != nil:
			fails = append(fails, fmt.Sprintf("%s: %v", c.name, err))
		case status != c.status:
			fails = append(fails, fmt.Sprintf("%s: status %d, want %d", c.name, status, c.status))
		case c.status != http.StatusOK && reached:
			fails = append(fails, c.name+": the request reached the upstream")
		case c.status == http.StatusUnauthorized && len(challenges) != 1:
			fails = append(fails, fmt.Sprintf("%s: WWW-Authenticate %q, want one", c.name, challenges))
		case c.status == http.StatusOK && (got.Get(gateway.HeaderScope) != c.scope || got.Get(gateway.HeaderAgentUser) != c.user ||
			len(got.Values(gateway.HeaderScope)) != 1 || len(got.Values(gateway.HeaderAgentUser)) > 1):
			fails = append(fails, fmt.Sprintf("%s: upstream got scope %q user %q, want %q %q", c.name,
				got.Values(gateway.HeaderScope), got.Values(gateway.HeaderAgentUser), c.scope, c.user))
		case got.Get("Authorization") != "":
			fails = append(fails, c.name+": the token reached the upstream")
		}
	}
	return fails
}

// noDecision checks what the client gets when the check cannot decide: the provider is broken, there were too many
// failed checks, or the hub is down. It stops the check.
func noDecision(ctx context.Context, edge string, stopCheck func()) []string {
	var fails []string
	ask := func(token string) (int, error) {
		status, _, err := get(ctx, edge+"/lab/app/mcp", map[string]string{"Authorization": "Bearer " + token})
		return status, err
	}
	expect := func(name string, want, status int, err error) {
		if err != nil || status != want {
			fails = append(fails, fmt.Sprintf("%s: status %d, %v, want %d", name, status, err, want))
		}
	}
	status, err := ask("broken")
	expect("the provider is broken", http.StatusServiceUnavailable, status, err)
	// The check allows 200 failed checks at once, and 20 more each second. So only the first refused request tells: 50 ms
	// later, the check allows one more.
	for range 2000 {
		if status, err = ask("unknown"); err != nil || status != http.StatusUnauthorized {
			break
		}
	}
	expect("too many failed checks", http.StatusTooManyRequests, status, err)
	stopCheck()
	status, err = ask("alice")
	expect("the hub is down", http.StatusServiceUnavailable, status, err)
	return fails
}

// get gives the status and the WWW-Authenticate headers of the answer.
func get(ctx context.Context, u string, headers map[string]string) (int, []string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header.Values("WWW-Authenticate"), nil
}

// serve serves h on a loopback port, and gives the address and a stop.
func serve(ctx context.Context, h http.Handler) (string, func(), error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn)}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() { _ = srv.Close() }, nil
}

// freePorts gives n free ports of a loopback address that this run has for itself. So no other process takes a port, or
// answers on it, before the edge listens there. Linux and Windows have all of 127.0.0.0/8.
func freePorts(ctx context.Context, n int) ([]string, error) {
	b := make([]byte, 3)
	_, _ = rand.Read(b)                                                         // It never fails.
	host := netip.AddrFrom4([4]byte{127, b[0] | 1, b[1], b[2]&^1 | 2}).String() // Not 127.0.0.1, and no .0 or .255 at the end.
	var out []string
	var lns []net.Listener
	defer func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}()
	for range n {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			return nil, err
		}
		lns = append(lns, ln)
		out = append(out, ln.Addr().String())
	}
	return out, nil
}

// waitReady waits until the edge's readiness address answers 200.
func waitReady(ctx context.Context, u string) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(30 * time.Second)
	for {
		if status, _, err := get(ctx, u, nil); err == nil && status == http.StatusOK {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return errors.New("the edge is not ready after 30 s")
		case <-tick.C:
		}
	}
}

// showLog prints the edge's log, a file of dir.
func showLog(dir, path string, out io.Writer) error {
	b, err := readFile(filepath.Join(dir, filepath.Base(path)))
	_, _ = fmt.Fprintln(out, strings.TrimSpace(string(b)))
	return err
}

// readFile reads a file of at most 1 MiB.
func readFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return guard.ReadAll(f, 1<<20)
}
