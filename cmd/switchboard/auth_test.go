package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/signin"
)

// deviceProvider is an OpenID provider with only the device grant, which signs in at the first poll.
func deviceProvider(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token",
			"device_authorization_endpoint": srv.URL + "/device",
		})
	})
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code": "d", "user_code": "WXYZ", "verification_uri": srv.URL + "/activate",
			"verification_uri_complete": srv.URL + "/activate?code=WXYZ", "expires_in": 60,
		})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Location", q.Get("redirect_uri")+"?code=c&state="+url.QueryEscape(q.Get("state")))
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "refresh_token": "r", "expires_in": 3600})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func testAuth(t *testing.T, hc *http.Client) (authEnv, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errs bytes.Buffer
	return authEnv{
		store: signin.Store{Dir: filepath.Join(t.TempDir(), "auth")}, http: hc, now: time.Now, stdout: &out, stderr: &errs,
		wait: func(context.Context, time.Duration) error { return nil },
	}, &out, &errs
}

func TestAuthLoginThenTokenAndHeader(t *testing.T) {
	t.Parallel()
	idp := deviceProvider(t)
	a, out, errs := testAuth(t, idp.Client())

	code := a.login(t.Context(), []string{"-issuer", idp.URL, "-client-id", "cli", "-profile", "lab"})
	if code != 0 || !strings.Contains(errs.String(), "enter the code WXYZ") || !strings.Contains(errs.String(), "Or open "+idp.URL+"/activate?code=WXYZ") {
		t.Fatalf("login = %d, %s", code, errs)
	}
	for _, c := range []struct {
		what string
		args []string
		want string
	}{
		{"token", []string{"-profile", "lab"}, "tok-1\n"},
		{"header", []string{"-profile", "lab"}, "Authorization: Bearer tok-1\n"},
		{"header", []string{"-profile", "lab", "-json"}, `{"Authorization":"Bearer tok-1"}` + "\n"},
	} {
		out.Reset()
		if code := a.print(t.Context(), c.what, c.args); code != 0 || out.String() != c.want {
			t.Errorf("%s %v = %d %q", c.what, c.args, code, out)
		}
	}
}

func TestAuthRefusesBadUse(t *testing.T) {
	t.Parallel()
	const usage = "usage:"
	issuer := []string{"-issuer", "https://idp.example", "-client-id", "x"}
	edge := []string{"-upstream", "https://edge.example/sb"}
	for _, c := range []struct {
		name string
		run  func(authEnv) int
		code int
		want string
	}{
		{"login without issuer", func(a authEnv) int { return a.login(t.Context(), []string{"-client-id", "x"}) }, 2, usage},
		{"login without client", func(a authEnv) int { return a.login(t.Context(), []string{"-issuer", "https://idp.example"}) }, 2, usage},
		{"login with an argument", func(a authEnv) int { return a.login(t.Context(), append(issuer, "extra")) }, 2, usage},
		{"login with a bad flag", func(a authEnv) int { return a.login(t.Context(), append(issuer, "-nope")) }, 2, usage},
		{"login on a public address", func(a authEnv) int { return a.login(t.Context(), append(issuer, "-listen", "0.0.0.0:8765")) }, 1, "must be a loopback address"},
		{"login without a port", func(a authEnv) int { return a.login(t.Context(), append(issuer, "-listen", "127.0.0.1")) }, 1, "must be a loopback address"},
		{"token of no profile", func(a authEnv) int { return a.print(t.Context(), "token", []string{"-profile", "none"}) }, 1, "switchboard auth:"},
		{"token with an argument", func(a authEnv) int { return a.print(t.Context(), "token", []string{"extra"}) }, 2, usage},
		{"token with a bad flag", func(a authEnv) int { return a.print(t.Context(), "token", []string{"-json"}) }, 2, usage},
		{"proxy without upstream", func(a authEnv) int { return a.proxy(t.Context(), nil) }, 2, usage},
		{"proxy with an argument", func(a authEnv) int { return a.proxy(t.Context(), append(edge, "extra")) }, 2, usage},
		{"proxy with a bad flag", func(a authEnv) int { return a.proxy(t.Context(), append(edge, "-nope")) }, 2, usage},
		{"proxy to plain http", func(a authEnv) int { return a.proxy(t.Context(), []string{"-upstream", "http://edge.example/sb"}) }, 1, "must be an https address"},
		{"proxy to no host", func(a authEnv) int { return a.proxy(t.Context(), []string{"-upstream", "https:///sb"}) }, 1, "must be an https address"},
		{"proxy to a bad address", func(a authEnv) int { return a.proxy(t.Context(), []string{"-upstream", "https://edge.example/%zz"}) }, 1, "must be an https address"},
		{"proxy on a public port", func(a authEnv) int { return a.proxy(t.Context(), append(edge, "-listen", "0.0.0.0:1")) }, 1, "must be a loopback address"},
		{"proxy without a port", func(a authEnv) int { return a.proxy(t.Context(), append(edge, "-listen", "127.0.0.1")) }, 1, "must be a loopback address"},
		{"proxy without a sign-in", func(a authEnv) int { return a.proxy(t.Context(), append(edge, "-listen", "127.0.0.1:0")) }, 1, "switchboard auth:"},
	} {
		a, _, errs := testAuth(t, http.DefaultClient)
		if code := c.run(a); code != c.code || !strings.Contains(errs.String(), c.want) {
			t.Errorf("%s = %d %q, want %d %q", c.name, code, errs, c.code, c.want)
		}
	}
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"auth", "nothing"}, &bytes.Buffer{}, &stderr); code != 2 || !strings.Contains(stderr.String(), "auth login") {
		t.Errorf("auth nothing = %d %s", code, stderr.String())
	}
	stderr.Reset()
	if code := run(t.Context(), []string{"auth"}, &bytes.Buffer{}, &stderr); code != 2 || !strings.Contains(stderr.String(), "auth login") {
		t.Errorf("auth = %d %s", code, stderr.String())
	}
}

// opener is a stderr that opens the sign-in address of the browser sign-in, as the user's browser would.
type opener struct {
	t    *testing.T
	hc   *http.Client
	text strings.Builder
}

func (o *opener) Write(p []byte) (int, error) {
	o.text.Write(p)
	for line := range strings.Lines(string(p)) {
		if u := strings.TrimSpace(line); strings.HasPrefix(u, "http") {
			go func() {
				req, _ := http.NewRequestWithContext(o.t.Context(), http.MethodGet, u, nil)
				if resp, err := o.hc.Do(req); err == nil {
					_ = resp.Body.Close()
				}
			}()
		}
	}
	return len(p), nil
}

func TestAuthLoginWithBrowserSkipsTheDeviceGrant(t *testing.T) {
	t.Parallel()
	idp := deviceProvider(t)
	a, out, _ := testAuth(t, idp.Client())
	o := &opener{t: t, hc: http.DefaultClient}
	a.stderr = o

	code := a.login(t.Context(), []string{"-issuer", idp.URL, "-client-id", "cli", "-browser", "-listen", "127.0.0.1:0"})

	if code != 0 || strings.Contains(o.text.String(), "enter the code") || !strings.Contains(o.text.String(), "ssh -L 0:127.0.0.1:0") {
		t.Fatalf("login = %d, %s", code, o.text.String())
	}
	out.Reset()
	if code := a.print(t.Context(), "token", nil); code != 0 || out.String() != "tok-1\n" {
		t.Errorf("token = %d %q", code, out)
	}
}

func TestAuthProxyRunsUntilTheContextEnds(t *testing.T) {
	t.Parallel()
	idp := deviceProvider(t)
	a, _, errs := testAuth(t, idp.Client())
	if code := a.login(t.Context(), []string{"-issuer", idp.URL, "-client-id", "cli"}); code != 0 {
		t.Fatalf("login = %d %s", code, errs)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	code := a.proxy(ctx, []string{"-upstream", "https://edge.example/sb", "-listen", addr})

	secret, err := a.store.ProxySecret("default")
	if code != 0 || err != nil || !strings.Contains(errs.String(), "Proxy on http://"+addr+"/"+secret+", to https://edge.example/sb") {
		t.Errorf("proxy = %d %s %v", code, errs, err)
	}
	// A new sign-in keeps the secret, so the client's address stays the same.
	if code := a.login(t.Context(), []string{"-issuer", idp.URL, "-client-id", "cli"}); code != 0 {
		t.Fatalf("login again = %d %s", code, errs)
	}
	if again, _ := a.store.ProxySecret("default"); again != secret {
		t.Errorf("the secret changed at a new sign-in: %q, was %q", again, secret)
	}
}
