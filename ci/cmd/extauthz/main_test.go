package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Commands{
		"agentgateway": fakeGateway(false), "agentgateway-leaky": fakeGateway(true), "agentgateway-broken": brokenGateway,
	})
	os.Exit(m.Run())
}

// TestEveryCasePassesBehindAGoodEdge runs the cases behind a fake agentgateway that does what docs/gateway.md,
// section 10.4, says the real one does.
func TestEveryCasePassesBehindAGoodEdge(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "agentgateway")
	testcmd.Link(t, bin)
	var out bytes.Buffer

	err := run(t.Context(), bin, &out)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "every case passed") {
		t.Errorf("output %q, want every case passed", out.String())
	}
}

// TestALeakyEdgeFails runs the cases behind a fake agentgateway that keeps the headers an agent sent, its token too.
func TestALeakyEdgeFails(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "agentgateway-leaky")
	testcmd.Link(t, bin)
	var out bytes.Buffer

	err := run(t.Context(), bin, &out)

	if err == nil || !strings.Contains(err.Error(), "2 cases failed") {
		t.Fatalf("run: %v, want 2 cases failed\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "FAIL: forged headers are replaced") ||
		!strings.Contains(out.String(), "FAIL: alice opens her scope: the token reached the upstream") || !strings.Contains(out.String(), "leaky edge") {
		t.Errorf("output %q, want the failed cases and the edge's log", out.String())
	}
}

func TestAnEdgeThatDoesNotStartFails(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	err := run(ctx, filepath.Join(t.TempDir(), "missing"), io.Discard)

	if err == nil {
		t.Fatal("run with no binary gave no error")
	}
}

func TestAnEdgeThatIsNeverReadyFailsWithItsLog(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "agentgateway-broken")
	testcmd.Link(t, bin)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var out bytes.Buffer

	err := run(ctx, bin, &out)

	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(out.String(), "bad config") {
		t.Errorf("run: %v, output %q, want a timeout and the edge's log", err, out.String())
	}
}

// brokenGateway ends at once.
func brokenGateway([]string) int {
	_, _ = fmt.Fprintln(os.Stderr, "bad config")
	return 1
}

// TestEachRunHasPortsOfItsOwnAddress stops another run, or another program on 127.0.0.1, from taking a port of this one.
func TestEachRunHasPortsOfItsOwnAddress(t *testing.T) {
	t.Parallel()
	hosts := map[string]bool{"127.0.0.1": true}
	for range 2 {
		ports, err := freePorts(t.Context(), 4)
		if err != nil {
			t.Fatal(err)
		}
		host, _, _ := strings.Cut(ports[0], ":")
		if hosts[host] || slices.ContainsFunc(ports, func(p string) bool { return !strings.HasPrefix(p, host+":") }) {
			t.Errorf("the ports %q are not on an address of their own", ports)
		}
		hosts[host] = true
	}
}

// fakeGateway is a small agentgateway for the config that config writes: HTTP extAuthz, one backend.
// leaky keeps the headers of the request where the check's headers must replace them.
func fakeGateway(leaky bool) testcmd.Func {
	return func(args []string) int {
		if len(args) != 2 || args[0] != "-f" {
			return 2
		}
		cfg, err := readConfig(args[1])
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if leaky {
			_, _ = fmt.Fprintln(os.Stderr, "leaky edge")
		}
		// The edge listens before the readiness address answers, so no case comes too early.
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort(cfg["bindAddress"], cfg["port"]))
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 1
		}
		ready := &http.Server{ReadHeaderTimeout: time.Second, Addr: cfg["readinessAddr"], Handler: http.HandlerFunc(
			func(http.ResponseWriter, *http.Request) {})}
		go func() { _ = ready.ListenAndServe() }()
		edge := &http.Server{ReadHeaderTimeout: time.Second, Handler: edgeHandler(cfg, leaky)}
		_, _ = fmt.Fprintln(os.Stderr, edge.Serve(ln))
		return 1
	}
}

// readConfig takes the values that the fake needs from the config, by key. The two host keys are extAuthz and backend.
func readConfig(path string) (map[string]string, error) {
	b, err := readFile(path)
	if err != nil {
		return nil, err
	}
	cfg := map[string]string{}
	for line := range strings.Lines(string(b)) {
		k, v, ok := strings.Cut(strings.TrimLeft(strings.TrimSpace(line), "- "), ": ")
		if !ok {
			continue
		}
		if k == "host" && cfg["checkHost"] == "" {
			k = "checkHost"
		}
		cfg[k] = strings.Trim(v, `'"[]`)
	}
	return cfg, nil
}

func edgeHandler(cfg map[string]string, leaky bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		check, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://"+cfg["checkHost"]+"/_scope/check", nil)
		check.Header.Set("X-Original-Uri", r.URL.Path)
		check.Header["Authorization"] = r.Header["Authorization"]
		resp, err := http.DefaultClient.Do(check)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			w.WriteHeader(resp.StatusCode)
			return
		}
		target := &url.URL{Scheme: "http", Host: cfg["host"]}
		proxy := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			if !leaky {
				pr.Out.Header.Del("Authorization")
			}
			for _, h := range []string{"X-Switchboard-Scope", "X-Switchboard-User"} {
				if leaky {
					pr.Out.Header.Add(h, resp.Header.Get(h))
				} else {
					pr.Out.Header.Set(h, resp.Header.Get(h))
				}
			}
		}}
		proxy.ServeHTTP(w, r)
	}
}

// readFile reads a file that run wrote in its folder.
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
	return guard.ReadAll(f, 64<<10)
}

func TestMainWithNoBinaryShowsTheUsage(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{nil, {"-nope"}} {
		if code := mainCode(args); code != 2 {
			t.Errorf("mainCode(%q) = %d, want 2", args, code)
		}
	}
}

func TestMainGivesTheResultOfTheRun(t *testing.T) {
	t.Parallel()
	good := filepath.Join(t.TempDir(), "agentgateway")
	testcmd.Link(t, good)
	leaky := filepath.Join(t.TempDir(), "agentgateway-leaky")
	testcmd.Link(t, leaky)

	if code := mainCode([]string{"-agentgateway", good}); code != 0 {
		t.Errorf("mainCode with a good edge = %d, want 0", code)
	}
	if code := mainCode([]string{"-agentgateway", leaky}); code != 1 {
		t.Errorf("mainCode with a leaky edge = %d, want 1", code)
	}
}

// TestCasesFindAnEdgeThatChecksNothing runs the cases against an edge that passes each request with a token, and
// refuses the rest after the upstream saw it.
func TestCasesFindAnEdgeThatChecksNothing(t *testing.T) {
	t.Parallel()
	rec := &recorder{seen: map[string]http.Header{}}
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.ServeHTTP(httptest.NewRecorder(), r)
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer edge.Close()

	fails := cases(t.Context(), edge.URL, rec)

	want := []string{
		`alice opens her scope: upstream got scope [] user [], want "s" "alice"`,
		`forged headers are replaced: upstream got scope ["t"] user ["mallory"], want "s" "alice"`,
		"alice cannot open bob's project: status 200, want 403",
		"no token: the request reached the upstream",
		"a token without sb: status 200, want 401",
		"a token of another audience: status 200, want 401",
		"an unknown token: status 200, want 401",
		"a forged user without a token: the request reached the upstream",
	}
	if !slices.Equal(fails, want) {
		t.Errorf("cases gave\n%s\nwant\n%s", strings.Join(fails, "\n"), strings.Join(want, "\n"))
	}
}
