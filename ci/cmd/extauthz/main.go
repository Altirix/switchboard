// Command extauthz checks the hub's scope check behind a real agentgateway, with its HTTP extAuthz policy, as
// docs/gateway.md, section 10.4, shows it. It runs a stub identity provider that knows a few tokens, the check of
// internal/authz, and a stub upstream that records the headers that reach it. Then it sends requests through
// agentgateway, and fails when a scope or a user is wrong, or when a header that an agent forged or its token gets through.
//
//	extauthz -agentgateway <path of the agentgateway binary>
//
// make extauthz fetches the pinned agentgateway release and runs it (docs/developer-guide.md, section 8).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
	bin := fs.String("agentgateway", "", "the agentgateway binary")
	if err := fs.Parse(args); err != nil || *bin == "" {
		fmt.Fprintln(os.Stderr, "usage: extauthz -agentgateway <path>")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := run(ctx, *bin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "extauthz:", err)
		return 1
	}
	return 0
}

// hosts is a hub with the project app at /sb and the project other.
type hosts struct{}

func (hosts) Self() string    { return "hub" }
func (hosts) Peers() []string { return nil }
func (hosts) Facts(string) authz.Facts {
	return authz.Facts{Known: true, Prefix: "/sb", Projects: map[string]authz.Project{"app": {Kind: "code"}, "other": {Kind: "code"}}}
}

// recorder is the stub upstream. It keeps the headers of each request, by path.
type recorder struct {
	mu   sync.Mutex
	seen map[string]http.Header
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec.mu.Lock()
	rec.seen[r.URL.Path] = r.Header.Clone()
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

func run(ctx context.Context, bin string, out io.Writer) error {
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
	check, err := newCheck(ctx, dir, "http://"+idpAddr)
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

	edge, logPath, stopEdge, err := startEdge(ctx, bin, dir, checkAddr, upAddr)
	if err != nil {
		if logPath != "" {
			err = errors.Join(err, showLog(dir, logPath, out))
		}
		return err
	}
	defer stopEdge()

	failures := cases(ctx, edge, rec)
	for _, f := range failures {
		_, _ = fmt.Fprintln(out, "FAIL:", f)
	}
	if len(failures) > 0 {
		return errors.Join(fmt.Errorf("%d cases failed", len(failures)), showLog(dir, logPath, out))
	}
	_, _ = fmt.Fprintln(out, "extauthz: every case passed")
	return nil
}

// errExited tells that agentgateway ended before it was ready.
var errExited = errors.New("agentgateway ended before it was ready")

// startEdge starts agentgateway and waits until it is ready. It gives the edge's address, the path of its log and a
// stop. Another process can take a free port before agentgateway listens there. agentgateway then ends, and startEdge
// tries again with other ports.
func startEdge(ctx context.Context, bin, dir, checkAddr, upAddr string) (edge, logPath string, stop func(), err error) {
	for range 5 {
		edge, logPath, stop, err = tryEdge(ctx, bin, dir, checkAddr, upAddr)
		if !errors.Is(err, errExited) {
			break
		}
	}
	return edge, logPath, stop, err
}

func tryEdge(ctx context.Context, bin, dir, checkAddr, upAddr string) (edge, logPath string, stop func(), err error) {
	ports, err := freePorts(ctx, 4)
	if err != nil {
		return "", "", nil, err
	}
	cfg := filepath.Join(dir, "agentgateway.yaml")
	if err := os.WriteFile(cfg, []byte(config(ports, checkAddr, upAddr)), 0o600); err != nil {
		return "", "", nil, err
	}
	logFile, err := os.CreateTemp(dir, "agentgateway-*.log")
	if err != nil {
		return "", "", nil, err
	}
	defer func() { _ = logFile.Close() }()
	agw := guard.Command(ctx, []string{"PATH=/usr/bin:/bin"}, bin, "-f", cfg)
	agw.Stdout, agw.Stderr = logFile, logFile
	if err := agw.Start(); err != nil {
		return "", "", nil, err
	}
	running, ended := context.WithCancelCause(ctx)
	go func() {
		_ = agw.Wait()
		ended(errExited)
	}()
	stop = func() {
		_ = agw.Process.Kill()
		<-running.Done()
	}
	if err := waitReady(running, "http://"+ports[2]+"/healthz/ready"); err != nil {
		stop()
		return "", logFile.Name(), nil, err
	}
	return "http://" + ports[0], logFile.Name(), stop, nil
}

// tokens are the tokens of the stub identity provider, with what it answers about each.
var tokens = map[string]string{
	"alice":        `{"active":true,"iss":"` + issuer + `","aud":"` + audience + `","sub":"alice","scope":"openid sb"}`,
	"no-sb":        `{"active":true,"iss":"` + issuer + `","aud":"` + audience + `","sub":"alice","scope":"openid"}`,
	"other-client": `{"active":true,"iss":"` + issuer + `","aud":"other","sub":"alice","scope":"openid sb"}`,
}

// introspect is the token introspection of the stub identity provider (RFC 7662).
func introspect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	answer, ok := tokens[r.PostFormValue("token")]
	if !ok {
		answer = `{"active":false}`
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, answer)
}

// newCheck makes the hub's check with two scopes: s holds app for alice, t holds other for bob.
func newCheck(ctx context.Context, dir, idp string) (*authz.Authz, error) {
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, err
	}
	az, err := authz.Open(ctx, st, dir, authz.Config{
		Hosts: hosts{}, Now: time.Now, Identity: &authz.Identity{
			URL: idp, Issuer: issuer, Audience: audience, Scope: "sb", Client: http.DefaultClient, Log: slog.Default(),
		},
	})
	if err != nil {
		return nil, err
	}
	for name, c := range map[string]struct{ project, user string }{"s": {"app", "alice"}, "t": {"other", "bob"}} {
		if _, err := az.Create(ctx, name, []authz.Member{{Host: "hub", Project: c.project}}, nil); err != nil {
			return nil, err
		}
		users := []string{c.user}
		if _, err := az.Update(ctx, name, authz.Edit{Users: &users}); err != nil {
			return nil, err
		}
	}
	return az, nil
}

// config is the agentgateway config of docs/gateway.md, section 10.4, on loopback ports.
func config(ports []string, checkAddr, upAddr string) string {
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
`, ports[1], ports[2], ports[3], host(ports[0]), port(ports[0]), checkAddr, upAddr)
}

// cases sends each request through agentgateway, and gives what went wrong.
func cases(ctx context.Context, edge string, rec *recorder) []string {
	var fails []string
	for _, c := range []struct {
		name    string
		path    string
		headers map[string]string
		status  int
		// scope and user are what the upstream must get. "" with a status of 200 is a bug of the case.
		scope, user string
	}{
		{"alice opens her scope", "/sb/app/mcp", map[string]string{"Authorization": "Bearer alice"}, 200, "s", "alice"},
		{"forged headers are replaced", "/sb/app/mcp", map[string]string{
			"Authorization": "Bearer alice", gateway.HeaderAgentUser: "mallory", gateway.HeaderScope: "t",
		}, 200, "s", "alice"},
		{"alice cannot open bob's project", "/sb/other/mcp", map[string]string{"Authorization": "Bearer alice"}, 403, "", ""},
		{"no token", "/sb/app/mcp", nil, 401, "", ""},
		{"a token without sb", "/sb/app/mcp", map[string]string{"Authorization": "Bearer no-sb"}, 401, "", ""},
		{"a token of another audience", "/sb/app/mcp", map[string]string{"Authorization": "Bearer other-client"}, 401, "", ""},
		{"an unknown token", "/sb/app/mcp", map[string]string{"Authorization": "Bearer unknown"}, 401, "", ""},
		{"a forged user without a token", "/sb/app/mcp", map[string]string{gateway.HeaderAgentUser: "alice", gateway.HeaderScope: "s"}, 401, "", ""},
	} {
		status, err := get(ctx, edge+c.path, c.headers)
		got, reached := rec.take(c.path)
		switch {
		case err != nil:
			fails = append(fails, fmt.Sprintf("%s: %v", c.name, err))
		case status != c.status:
			fails = append(fails, fmt.Sprintf("%s: status %d, want %d", c.name, status, c.status))
		case c.status != http.StatusOK && reached:
			fails = append(fails, c.name+": the request reached the upstream")
		case c.status == http.StatusOK && (got.Get(gateway.HeaderScope) != c.scope || got.Get(gateway.HeaderAgentUser) != c.user ||
			len(got.Values(gateway.HeaderScope)) != 1 || len(got.Values(gateway.HeaderAgentUser)) != 1):
			fails = append(fails, fmt.Sprintf("%s: upstream got scope %q user %q, want %q %q", c.name,
				got.Values(gateway.HeaderScope), got.Values(gateway.HeaderAgentUser), c.scope, c.user))
		case got.Get("Authorization") != "":
			fails = append(fails, c.name+": the token reached the upstream")
		}
	}
	return fails
}

func get(ctx context.Context, u string, headers map[string]string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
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

// freePorts gives n loopback addresses that were free a moment ago.
func freePorts(ctx context.Context, n int) ([]string, error) {
	var out []string
	var lns []net.Listener
	defer func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}()
	for range n {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		lns = append(lns, ln)
		out = append(out, ln.Addr().String())
	}
	return out, nil
}

// waitReady waits until agentgateway's readiness address answers 200.
func waitReady(ctx context.Context, u string) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(30 * time.Second)
	for {
		if status, err := get(ctx, u, nil); err == nil && status == http.StatusOK {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-deadline:
			return errors.New("agentgateway is not ready after 30 s")
		case <-tick.C:
		}
	}
}

// showLog prints agentgateway's log, a file of dir.
func showLog(dir, path string, out io.Writer) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	b, err := guard.ReadAll(f, 64<<10)
	_, _ = fmt.Fprintln(out, strings.TrimSpace(string(b)))
	return err
}
