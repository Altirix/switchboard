package signin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// scripted is a provider whose device and token endpoints give fixed answers, in order.
type scripted struct {
	*httptest.Server
	device      answer
	tokens      []answer
	discoveryAt int
}

type answer struct {
	status int
	body   map[string]any
}

func newScripted(t *testing.T, s *scripted) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		if s.discoveryAt != 0 {
			w.WriteHeader(s.discoveryAt)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": s.URL, "authorization_endpoint": s.URL + "/authorize", "token_endpoint": s.URL + "/token",
			"device_authorization_endpoint": s.URL + "/device",
		})
	})
	write := func(w http.ResponseWriter, a answer) {
		if a.status != 0 {
			w.WriteHeader(a.status)
		}
		_ = json.NewEncoder(w).Encode(a.body)
	}
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, _ *http.Request) { write(w, s.device) })
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		a := s.tokens[0]
		if len(s.tokens) > 1 {
			s.tokens = s.tokens[1:]
		}
		write(w, a)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &Client{
		HTTP: s.Client(), ID: "cli", Scope: "openid sb",
		Provider: Provider{Issuer: s.URL, TokenEndpoint: s.URL + "/token", DeviceEndpoint: s.URL + "/device"},
		Now:      func() time.Time { return now },
		Wait: func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		},
	}
}

func goodDevice(s *httptest.Server) map[string]any {
	return map[string]any{"device_code": "d", "user_code": "U", "verification_uri": s.URL + "/activate", "expires_in": 60}
}

var granted = answer{body: map[string]any{"access_token": "a", "expires_in": 60}}

func TestTheDeviceGrantRefusesABadDeviceAnswer(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		edit func(map[string]any) map[string]any
		code int
		want string
	}{
		"an HTTP error":           {func(m map[string]any) map[string]any { return m }, http.StatusBadRequest, "refused the device authorization: HTTP 400"},
		"an error":                {func(m map[string]any) map[string]any { m["error"] = "invalid_client"; return m }, 0, "refused the device authorization: invalid_client"},
		"no device code":          {func(m map[string]any) map[string]any { delete(m, "device_code"); return m }, 0, "no device_code or user_code"},
		"no user code":            {func(m map[string]any) map[string]any { delete(m, "user_code"); return m }, 0, "no device_code or user_code"},
		"a plain http address":    {func(m map[string]any) map[string]any { m["verification_uri"] = "http://idp.example/a"; return m }, 0, "verification_uri"},
		"no verification address": {func(m map[string]any) map[string]any { delete(m, "verification_uri"); return m }, 0, "verification_uri"},
		"a control character": {func(m map[string]any) map[string]any {
			m["verification_uri"] = s0(m) + "/a\u009b2J"
			return m
		}, 0, "the verification_uri is not a plain https address"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &scripted{tokens: []answer{granted}}
			cl := newScripted(t, s)
			s.device = answer{status: orOK(c.code), body: c.edit(goodDevice(s.Server))}
			shown := false

			_, err := cl.Device(t.Context(), func(DevicePrompt) { shown = true })

			if err == nil || !strings.Contains(err.Error(), c.want) || shown {
				t.Errorf("err = %v, shown %v; want %q and nothing shown", err, shown, c.want)
			}
		})
	}
}

// orOK gives the status of a case, 200 when the case names none.
func orOK(code int) int {
	if code == 0 {
		return http.StatusOK
	}
	return code
}

func TestADeviceCodeWithoutAnEndWaitsForTheSignIn(t *testing.T) {
	t.Parallel()
	s := &scripted{tokens: []answer{{status: http.StatusBadRequest, body: map[string]any{"error": "authorization_pending"}}, granted}}
	c := newScripted(t, s)
	d := goodDevice(s.Server)
	delete(d, "expires_in")
	s.device = answer{body: d}

	tok, err := c.Device(t.Context(), func(DevicePrompt) {})

	if err != nil || tok.AccessToken != "a" {
		t.Errorf("token = %+v, %v", tok, err)
	}
}

func TestTheDeviceGrantRefusesATokenAnswerWithoutAToken(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		a    answer
		want string
	}{
		"200 without a token":        {answer{body: map[string]any{"token_type": "Bearer"}}, "sign-in: no access token"},
		"an HTTP error with a token": {answer{status: http.StatusBadGateway, body: map[string]any{"access_token": "a"}}, "sign-in: HTTP 502"},
		"an unknown error":           {answer{status: http.StatusBadRequest, body: map[string]any{"error": "access_denied", "error_description": "no"}}, "sign-in: access_denied: no"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &scripted{tokens: []answer{c.a}}
			cl := newScripted(t, s)
			s.device = answer{body: goodDevice(s.Server)}

			_, err := cl.Device(t.Context(), func(DevicePrompt) {})

			if !errors.Is(err, ErrSignIn) || err.Error() != c.want {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestRefreshRefusesEachBadTokenAnswer(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		a    answer
		want string
	}{
		"an error with a token":      {answer{body: map[string]any{"access_token": "a", "error": "invalid_grant"}}, "sign-in: the provider refused: invalid_grant"},
		"an HTTP error with a token": {answer{status: http.StatusUnauthorized, body: map[string]any{"access_token": "a"}}, "sign-in: the provider refused: HTTP 401"},
		"no token":                   {answer{body: map[string]any{}}, "sign-in: the provider refused: no access token"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &scripted{tokens: []answer{c.a}}
			cl := newScripted(t, s)

			_, err := cl.Refresh(t.Context(), "r")

			if err == nil || err.Error() != c.want {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestATokenWithoutALifetimeHasNoExpiry(t *testing.T) {
	t.Parallel()
	s := &scripted{tokens: []answer{{body: map[string]any{"access_token": "a"}}}}
	c := newScripted(t, s)

	tok, err := c.Refresh(t.Context(), "r")

	if err != nil || !tok.Expiry.IsZero() || tok.RefreshToken != "r" {
		t.Errorf("token = %+v, %v", tok, err)
	}
}

func TestDiscoveryRefusesAnHTTPError(t *testing.T) {
	t.Parallel()
	s := &scripted{discoveryAt: http.StatusNotFound}
	c := newScripted(t, s)

	_, err := Discover(t.Context(), c.HTTP, s.URL)

	if err == nil || !strings.HasSuffix(err.Error(), ": HTTP 404") {
		t.Errorf("err = %v, want HTTP 404", err)
	}
}

func TestCheckURLTakesHTTPSOrALoopbackHost(t *testing.T) {
	t.Parallel()
	for raw, ok := range map[string]bool{
		"https://idp.example":       true,
		"http://127.0.0.1:9000/x":   true,
		"http://localhost/x":        true,
		"http://[::1]:9000":         true,
		"http://idp.example":        false,
		"ftp://127.0.0.1/x":         false,
		"https:///x":                false,
		"https://idp.example/%zz":   false,
		"http://127.0.0.2.example/": false,
	} {
		if err := checkURL(raw); (err == nil) != ok {
			t.Errorf("checkURL(%q) = %v, want ok %v", raw, err, ok)
		}
	}
}

func TestDescribeNamesTheProvidersError(t *testing.T) {
	t.Parallel()
	for want, c := range map[string]struct {
		a      tokenAnswer
		status int
	}{
		"invalid_grant: expired": {tokenAnswer{Error: "invalid_grant", Description: "expired"}, http.StatusBadRequest},
		"invalid_grant":          {tokenAnswer{Error: "invalid_grant"}, http.StatusBadRequest},
		"no access token":        {tokenAnswer{}, http.StatusOK},
		"HTTP 500":               {tokenAnswer{Description: "down"}, http.StatusInternalServerError},
		"HTTP 200":               {tokenAnswer{AccessToken: "a", Description: "odd"}, http.StatusOK},
	} {
		if got := describe(c.a, c.status); got != want {
			t.Errorf("describe(%+v, %d) = %q, want %q", c.a, c.status, got, want)
		}
	}
}

func TestTheCallbackNeedsACodeOrAnError(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]int{
		"state=s":                 http.StatusBadRequest,
		"state=s&code=c":          http.StatusOK,
		"state=s&error=denied":    http.StatusOK,
		"state=other&code=c":      http.StatusBadRequest,
		"state=s&code=c&error=no": http.StatusOK,
	} {
		got := make(chan url.Values, 1)
		w := httptest.NewRecorder()

		callback("s", got).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, callbackPath+"?"+query, nil))

		if w.Code != want {
			t.Errorf("%s: status %d, want %d", query, w.Code, want)
		}
	}
}

func TestWaitEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := wait(t.Context(), time.Millisecond); err != nil {
		t.Errorf("wait = %v", err)
	}
	if err := wait(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("wait after cancel = %v", err)
	}
}

// s0 gives the provider's address of a device answer.
func s0(m map[string]any) string {
	return strings.TrimSuffix(m["verification_uri"].(string), "/activate")
}

func TestTheDevicePromptShowsOnlyPlainText(t *testing.T) {
	t.Parallel()
	s := &scripted{tokens: []answer{granted}}
	cl := newScripted(t, s)
	body := goodDevice(s.Server)
	body["user_code"] = "AB\x1b[2JCD"
	body["verification_uri_complete"] = "javascript:alert(1)"
	s.device = answer{status: http.StatusOK, body: body}
	var got DevicePrompt

	_, err := cl.Device(t.Context(), func(d DevicePrompt) { got = d })

	if err != nil || got.UserCode != "AB?[2JCD" || got.VerificationURIComplete != "" {
		t.Errorf("prompt = %+v, err %v", got, err)
	}
}

func TestTheProviderTextIsMadePrintable(t *testing.T) {
	t.Parallel()
	got := describe(tokenAnswer{Error: "invalid_grant", Description: "bad\x1b]0;x\x07 \u009b"}, http.StatusBadRequest)
	if want := "invalid_grant: bad?]0;x? ?"; got != want {
		t.Errorf("describe = %q, want %q", got, want)
	}
}

func TestASignInFollowsNoRedirect(t *testing.T) {
	t.Parallel()
	reached := false
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/elsewhere", func(http.ResponseWriter, *http.Request) { reached = true })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl := &Client{HTTP: srv.Client(), ID: "cli", Provider: Provider{TokenEndpoint: srv.URL + "/token"}, Now: time.Now}

	_, err := cl.Refresh(t.Context(), "refresh-1")

	if err == nil || !strings.Contains(err.Error(), "the provider answered with a redirect") || reached {
		t.Errorf("err = %v, reached %v", err, reached)
	}
}
