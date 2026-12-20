package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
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
	testcmd.Main(testcmd.Commands{"agentgateway": fakeGateway(false), "agentgateway-leaky": fakeGateway(true)})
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

// TestALeakyEdgeFails runs the cases behind a fake agentgateway that keeps the headers an agent sent.
func TestALeakyEdgeFails(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "agentgateway-leaky")
	testcmd.Link(t, bin)
	var out bytes.Buffer

	err := run(t.Context(), bin, &out)

	if err == nil || !strings.Contains(err.Error(), "1 cases failed") {
		t.Fatalf("run: %v, want 1 cases failed\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "FAIL: forged headers are replaced") || !strings.Contains(out.String(), "leaky edge") {
		t.Errorf("output %q, want the failed case and the edge's log", out.String())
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

// fakeGateway is a small agentgateway for the config that config writes: JWT check, HTTP extAuthz, one backend.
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
		ready := &http.Server{ReadHeaderTimeout: time.Second, Addr: cfg["readinessAddr"], Handler: http.HandlerFunc(
			func(http.ResponseWriter, *http.Request) {})}
		go func() { _ = ready.ListenAndServe() }()
		edge := &http.Server{ReadHeaderTimeout: time.Second, Addr: cfg["bindAddress"] + ":" + cfg["port"], Handler: edgeHandler(cfg, leaky)}
		_, _ = fmt.Fprintln(os.Stderr, edge.ListenAndServe())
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
		claims, ok := verify(cfg, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		check, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://"+cfg["checkHost"]+"/_scope/check", nil)
		check.Header.Set("X-Original-Uri", r.URL.Path)
		check.Header.Set("X-Switchboard-Identity", cfg["x-switchboard-identity"])
		check.Header.Set("X-Switchboard-User", fmt.Sprint(claims["sub"]))
		check.Header.Set("X-Switchboard-Grant", fmt.Sprint(claims["scope"]))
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

// verify checks an ES256 JWT against the JWKS file, the issuer, the audience and the expiry, and gives its claims.
func verify(cfg map[string]string, token string) (map[string]any, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, false
	}
	pub, err := readKey(cfg["file"])
	if err != nil {
		return nil, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, false
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if json.Unmarshal(body, &claims) != nil {
		return nil, false
	}
	exp, _ := claims["exp"].(float64)
	auds, _ := claims["aud"].(string)
	return claims, claims["iss"] == cfg["issuer"] && slices.Contains(strings.Split(auds, ","), cfg["audiences"]) &&
		int64(exp) > time.Now().Unix()
}

func readKey(path string) (*ecdsa.PublicKey, error) {
	b, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []struct {
			X string `json:"x"`
			Y string `json:"y"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return nil, err
	}
	if len(set.Keys) != 1 {
		return nil, fmt.Errorf("jwks: %d keys, want 1", len(set.Keys))
	}
	x, err := base64.RawURLEncoding.DecodeString(set.Keys[0].X)
	if err != nil {
		return nil, err
	}
	y, err := base64.RawURLEncoding.DecodeString(set.Keys[0].Y)
	if err != nil {
		return nil, err
	}
	raw := append(append([]byte{4}, x...), y...)
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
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

	fails := cases(t.Context(), edge.URL, rec, func(map[string]any) string { return "token" })

	want := []string{
		`alice opens her scope: upstream got scope [] user [], want "s" "alice"`,
		`forged headers are replaced: upstream got scope ["t"] user ["mallory"], want "s" "alice"`,
		"alice cannot open bob's project: status 200, want 403",
		"no token: the request reached the upstream",
		"a token without sb: status 200, want 401",
		"a token of another audience: status 200, want 401",
		"a forged user without a token: the request reached the upstream",
	}
	if !slices.Equal(fails, want) {
		t.Errorf("cases gave\n%s\nwant\n%s", strings.Join(fails, "\n"), strings.Join(want, "\n"))
	}
}
