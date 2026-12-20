package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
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
	if code != 0 || !strings.Contains(errs.String(), "enter the code WXYZ") {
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
	a, _, _ := testAuth(t, http.DefaultClient)
	for name, code := range map[string]int{
		"login without issuer": a.login(t.Context(), []string{"-client-id", "x"}),
		"login on a public address": a.login(t.Context(), []string{
			"-issuer", "https://idp.example", "-client-id", "x",
			"-listen", "0.0.0.0:8765",
		}),
		"token of no profile":     a.print(t.Context(), "token", []string{"-profile", "none"}),
		"proxy to plain http":     a.proxy(t.Context(), []string{"-upstream", "http://edge.example/sb"}),
		"proxy on a public port":  a.proxy(t.Context(), []string{"-upstream", "https://edge.example/sb", "-listen", "0.0.0.0:1"}),
		"proxy without a sign-in": a.proxy(t.Context(), []string{"-upstream", "https://edge.example/sb", "-listen", "127.0.0.1:0"}),
	} {
		if code == 0 {
			t.Errorf("%s = 0", name)
		}
	}
	var stderr bytes.Buffer
	if code := run(t.Context(), []string{"auth", "nothing"}, &bytes.Buffer{}, &stderr); code != 2 || !strings.Contains(stderr.String(), "auth login") {
		t.Errorf("auth nothing = %d %s", code, stderr.String())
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

	if code != 0 {
		t.Errorf("proxy = %d %s", code, errs)
	}
}
