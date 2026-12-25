package signin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProvider is an OpenID provider with a device grant, a browser grant and refresh.
type fakeProvider struct {
	*httptest.Server
	mu sync.Mutex
	// pending is how many polls of the device grant answer authorization_pending, then slow is how many answer
	// slow_down, before the token.
	pending, slow int
	// noDevice leaves the device grant out of the discovery document.
	noDevice bool
	// refused makes the token endpoint refuse each grant.
	refused bool
	// challenge is the PKCE challenge of the last authorization request.
	challenge string
	forms     []url.Values
	issued    int
}

func newProvider(t *testing.T) *fakeProvider {
	t.Helper()
	p := &fakeProvider{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		doc := map[string]string{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
		}
		if !p.noDevice {
			doc["device_authorization_endpoint"] = p.URL + "/device"
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.record(r.PostForm)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code": "dev-1", "user_code": "ABCD-EFGH", "verification_uri": p.URL + "/activate",
			"expires_in": 600, "interval": 1,
		})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		p.mu.Lock()
		p.challenge = q.Get("code_challenge")
		p.mu.Unlock()
		// The test's browser follows the redirect to the client's loopback address.
		w.Header().Set("Location", q.Get("redirect_uri")+"?"+url.Values{"code": {"code-1"}, "state": {q.Get("state")}}.Encode())
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("POST /token", p.token)
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

func (p *fakeProvider) record(f url.Values) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forms = append(p.forms, f)
}

func (p *fakeProvider) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f := r.PostForm
	p.record(f)
	p.mu.Lock()
	defer p.mu.Unlock()
	fail := func(code string) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	switch {
	case p.refused:
		fail("invalid_grant")
		return
	case f.Get("grant_type") == "urn:ietf:params:oauth:grant-type:device_code" && p.pending > 0:
		p.pending--
		fail("authorization_pending")
		return
	case f.Get("grant_type") == "urn:ietf:params:oauth:grant-type:device_code" && p.slow > 0:
		p.slow--
		fail("slow_down")
		return
	case f.Get("grant_type") == "authorization_code":
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if f.Get("code") != "code-1" || base64.RawURLEncoding.EncodeToString(sum[:]) != p.challenge {
			fail("invalid_grant")
			return
		}
	}
	p.issued++
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "access-" + strconv.Itoa(p.issued), "refresh_token": "refresh-" + strconv.Itoa(p.issued),
		"token_type": "Bearer", "expires_in": 300, "scope": "openid sb",
	})
}

// client gives a client of the provider with a fixed clock and no wait between polls. waits gets each wait.
func (p *fakeProvider) client(t *testing.T, now *time.Time, waits *[]time.Duration) *Client {
	t.Helper()
	pr, err := Discover(t.Context(), p.Client(), p.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{
		HTTP: p.Client(), Provider: pr, ID: "cli", Scope: "openid sb",
		Now: func() time.Time { return *now },
		Wait: func(_ context.Context, d time.Duration) error {
			*waits = append(*waits, d)
			*now = now.Add(d)
			return nil
		},
	}
}

func TestTheDeviceGrantWaitsForTheSignIn(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	p.pending, p.slow = 2, 1
	now, waits := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), []time.Duration{}
	c := p.client(t, &now, &waits)
	var shown DevicePrompt

	tok, err := c.Device(t.Context(), func(d DevicePrompt) { shown = d })

	if err != nil || tok.AccessToken != "access-1" || tok.RefreshToken != "refresh-1" || !tok.Expiry.Equal(now.Add(300*time.Second)) {
		t.Fatalf("token = %+v, %v", tok, err)
	}
	if shown.UserCode != "ABCD-EFGH" || !strings.HasSuffix(shown.VerificationURI, "/activate") {
		t.Errorf("shown = %+v", shown)
	}
	// The provider's interval of 1 s is below the floor of 5 s. slow_down adds 5 s.
	want := []time.Duration{5 * time.Second, 5 * time.Second, 5 * time.Second, 10 * time.Second}
	if len(waits) != len(want) || waits[3] != want[3] || waits[0] != want[0] {
		t.Errorf("waits = %v, want %v", waits, want)
	}
	if got := p.forms[0]; got.Get("scope") != "openid sb" || got.Get("client_id") != "cli" {
		t.Errorf("device form = %v", got)
	}
}

func TestTheDeviceGrantStopsAtARefusalOrTheCodesEnd(t *testing.T) {
	t.Parallel()
	refused := newProvider(t)
	refused.refused = true
	slow := newProvider(t)
	slow.pending = 1000
	for name, p := range map[string]*fakeProvider{"refused": refused, "the code ends": slow} {
		now, waits := time.Now(), []time.Duration{}

		_, err := p.client(t, &now, &waits).Device(t.Context(), func(DevicePrompt) {})

		if !errors.Is(err, ErrSignIn) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestAProviderWithoutTheDeviceGrantSaysSo(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	p.noDevice = true
	now, waits := time.Now(), []time.Duration{}

	_, err := p.client(t, &now, &waits).Device(t.Context(), func(DevicePrompt) {})

	if !errors.Is(err, ErrSignIn) || !strings.Contains(err.Error(), "no device authorization grant") {
		t.Errorf("err = %v", err)
	}
}

func TestTheBrowserSignInUsesPKCEAndTheState(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	now, waits := time.Now(), []time.Duration{}
	c := p.client(t, &now, &waits)
	browser := p.Client()

	tok, err := c.Browser(t.Context(), "127.0.0.1:0", func(authURL string) {
		go func() {
			// A wrong state is refused, and the right sign-in still goes through.
			u, _ := url.Parse(authURL)
			q := u.Query()
			bad, _ := url.Parse(q.Get("redirect_uri"))
			bad.RawQuery = "code=x&state=wrong"
			if resp, err := get(browser, bad.String()); err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusBadRequest {
					t.Errorf("a wrong state = %d", resp.StatusCode)
				}
			}
			if resp, err := get(browser, authURL); err == nil {
				_ = resp.Body.Close()
			}
		}()
	})

	if err != nil || tok.AccessToken != "access-1" {
		t.Fatalf("token = %+v, %v", tok, err)
	}
}

func TestTheBrowserSignInKeepsTheEndpointsQueryAndShowsPlainText(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	now, waits := time.Now(), []time.Duration{}
	c := p.client(t, &now, &waits)
	c.Provider.AuthorizationEndpoint = p.URL + "/\u009bauthorize?policy=lab"
	var shown string

	_, err := c.Browser(t.Context(), "127.0.0.1:0", func(authURL string) {
		shown = authURL
		u, _ := url.Parse(authURL)
		answer := url.Values{"error": {"no\x1b[2J"}, "state": {u.Query().Get("state")}}
		if resp, err := get(p.Client(), u.Query().Get("redirect_uri")+"?"+answer.Encode()); err == nil {
			_ = resp.Body.Close()
		}
	})

	u, _ := url.Parse(shown)
	if q := u.Query(); q.Get("policy") != "lab" || q.Get("response_type") != "code" || printable(shown) != shown {
		t.Errorf("address = %q, want the endpoint's query and the sign-in's, in plain text", shown)
	}
	if !errors.Is(err, ErrSignIn) || !strings.HasSuffix(err.Error(), "refused: no?[2J") {
		t.Errorf("err = %q", err)
	}
}

// get is a GET with a context of its own, as from a browser.
func get(hc *http.Client, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	return hc.Do(req)
}

func TestDiscoveryNeedsTheSameIssuerAndHTTPS(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	for name, issuer := range map[string]string{
		"another issuer": p.URL + "/other",
		"plain http":     "http://idp.example",
		"no address":     "idp",
	} {
		if _, err := Discover(t.Context(), p.Client(), issuer); err == nil {
			t.Errorf("%s: discovery took %s", name, issuer)
		}
	}
}

func TestFreshRefreshesOnlyNearTheEndAndSaves(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	now, waits := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), []time.Duration{}
	c := p.client(t, &now, &waits)
	st := Store{Dir: filepath.Join(t.TempDir(), "auth")}
	if err := st.Save("lab", Profile{
		Issuer: p.URL, Provider: c.Provider, ClientID: "cli", Scope: "openid sb",
		Token: Token{AccessToken: "old", RefreshToken: "r0", Expiry: now.Add(10 * time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}

	early, err1 := st.Fresh(t.Context(), c, "lab")
	now = now.Add(9*time.Minute + 30*time.Second)
	late, err2 := st.Fresh(t.Context(), c, "lab")
	saved, _ := st.Load("lab")

	if err1 != nil || err2 != nil || early != "old" || late != "access-1" || saved.Token.RefreshToken != "refresh-1" {
		t.Errorf("early %q %v, late %q %v, saved %+v", early, err1, late, err2, saved.Token)
	}
	if got := p.forms[len(p.forms)-1]; got.Get("grant_type") != "refresh_token" || got.Get("refresh_token") != "r0" {
		t.Errorf("refresh form = %v", got)
	}
	info, _ := os.Stat(filepath.Join(st.Dir, "lab.json"))
	dir, _ := os.Stat(st.Dir)
	if info.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
		t.Errorf("modes = %v %v", info.Mode(), dir.Mode())
	}
}

// A provider that takes a refresh token once could end the sign-in when two requests send the same one.
func TestRequestsAtTheSameTimeRefreshOnce(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	now, waits := time.Now(), []time.Duration{}
	c := p.client(t, &now, &waits)
	st := Store{Dir: filepath.Join(t.TempDir(), "auth")}
	if err := st.Save("lab", Profile{Provider: c.Provider, ClientID: "cli", Token: Token{AccessToken: "old", RefreshToken: "r0", Expiry: now}}); err != nil {
		t.Fatal(err)
	}
	before := len(p.forms)

	var wg sync.WaitGroup
	tokens := make([]string, 8)
	for i := range tokens {
		wg.Go(func() {
			own := *c
			tok, err := st.Fresh(t.Context(), &own, "lab")
			if err != nil {
				t.Errorf("fresh: %v", err)
			}
			tokens[i] = tok
		})
	}
	wg.Wait()

	if n := len(p.forms) - before; n != 1 || slices.ContainsFunc(tokens, func(tok string) bool { return tok != "access-1" }) {
		t.Errorf("%d refreshes gave %q, want one refresh for all", n, tokens)
	}
}

// leaving is a transport whose caller leaves when a request starts.
type leaving struct {
	http.RoundTripper
	leave func()
}

func (l leaving) RoundTrip(r *http.Request) (*http.Response, error) {
	l.leave()
	return l.RoundTripper.RoundTrip(r)
}

// The provider has used up the old refresh token by then, so the new one must reach the file.
func TestARefreshIsSavedWhenItsCallerLeaves(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	now, waits := time.Now(), []time.Duration{}
	c := p.client(t, &now, &waits)
	st := Store{Dir: filepath.Join(t.TempDir(), "auth")}
	if err := st.Save("lab", Profile{Provider: c.Provider, ClientID: "cli", Token: Token{AccessToken: "old", RefreshToken: "r0", Expiry: now}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.HTTP = &http.Client{Transport: leaving{p.Client().Transport, cancel}}

	_, err := st.Fresh(ctx, c, "lab")

	if saved, _ := st.Load("lab"); err != nil || saved.Token.RefreshToken != "refresh-1" {
		t.Errorf("saved %+v, %v, want the new refresh token", saved.Token, err)
	}
}

func TestARefusedRefreshAsksForANewSignIn(t *testing.T) {
	t.Parallel()
	p := newProvider(t)
	p.refused = true
	now, waits := time.Now(), []time.Duration{}
	c := p.client(t, &now, &waits)
	st := Store{Dir: filepath.Join(t.TempDir(), "auth")}
	_ = st.Save("lab", Profile{Provider: c.Provider, ClientID: "cli", Token: Token{AccessToken: "old", RefreshToken: "r", Expiry: now}})

	_, err := st.Fresh(t.Context(), c, "lab")
	_, errNone := st.Fresh(t.Context(), c, "none")
	_, errName := st.Load("../x")

	if !errors.Is(err, ErrSignIn) || !errors.Is(errNone, ErrNoProfile) || errName == nil {
		t.Errorf("errs = %v, %v, %v", err, errNone, errName)
	}
}

func TestTheProxyAddsTheTokenAndDropsTheClientsCredentials(t *testing.T) {
	t.Parallel()
	var got http.Header
	var path string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, path = r.Header.Clone(), r.URL.Path
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(edge.Close)
	up, _ := url.Parse(edge.URL + "/sb/")
	h := Proxy(up, "s3cret", func(context.Context) (string, error) { return "tok", nil })
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/s3cret/app/mcp", strings.NewReader("{}"))
	req.Host = "127.0.0.1:8770"
	req.Header.Set("Authorization", "Bearer agent-own")
	req.Header.Set("X-Switchboard-User", "mallory")
	req.Header.Set("Cookie", "a=b")
	w := httptest.NewRecorder()

	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK || path != "/sb/app/mcp" || got.Get("Authorization") != "Bearer tok" ||
		got.Get("X-Switchboard-User") != "" || got.Get("Cookie") != "" {
		t.Errorf("edge got %d %s %v", w.Code, path, got)
	}
}

func TestTheProxyAnswers401WithoutAToken(t *testing.T) {
	t.Parallel()
	up, _ := url.Parse("http://127.0.0.1:1/")
	h := Proxy(up, "s3cret", func(context.Context) (string, error) { return "", ErrNoProfile })
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/s3cret/x", nil)
	req.Host = "localhost:8770"

	h.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("code = %d", w.Code)
	}
}

// TestTheProxyTakesOnlyItsSecretAndALoopbackHost: another user of the machine does not know the secret, and a web
// page that reaches the proxy through DNS rebinding sends its own host name.
func TestTheProxyTakesOnlyItsSecretAndALoopbackHost(t *testing.T) {
	t.Parallel()
	var paths []string
	edge := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { paths = append(paths, r.URL.Path) }))
	t.Cleanup(edge.Close)
	up, _ := url.Parse(edge.URL + "/sb")
	calls := 0
	h := Proxy(up, "s3cret", func(context.Context) (string, error) { calls++; return "tok", nil })
	for _, c := range []struct {
		host, path string
		want       int
	}{
		{"127.0.0.1:8770", "/s3cret/app/mcp", http.StatusOK},
		{"localhost:8770", "/s3cret", http.StatusOK},
		{"[::1]:8770", "/s3cret/", http.StatusOK},
		{"localhost", "/s3cret/app/mcp", http.StatusOK},
		{"127.0.0.1:8770", "/app/mcp", http.StatusNotFound},
		{"127.0.0.1:8770", "/s3cre/app/mcp", http.StatusNotFound},
		{"127.0.0.1:8770", "/s3cretx/app/mcp", http.StatusNotFound},
		{"127.0.0.1:8770", "/", http.StatusNotFound},
		{"attacker.example:8770", "/s3cret/app/mcp", http.StatusMisdirectedRequest},
		{"127.0.0.1.attacker.example", "/s3cret/app/mcp", http.StatusMisdirectedRequest},
		{"127.0.0.1:8770", "/s3cret/app/../../hw/mcp", http.StatusBadRequest},
		{"127.0.0.1:8770", "/s3cret/./app/mcp", http.StatusBadRequest},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, c.path, nil)
		req.Host = c.host
		w := httptest.NewRecorder()

		h.ServeHTTP(w, req)

		if w.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.host, c.path, w.Code, c.want)
		}
	}
	if want := []string{"/sb/app/mcp", "/sb/", "/sb/", "/sb/app/mcp"}; calls != 4 || !slices.Equal(paths, want) {
		t.Errorf("the edge got %v after %d tokens, want %v", paths, calls, want)
	}
	open := Proxy(up, "", func(context.Context) (string, error) { return "tok", nil })
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "//app/mcp", nil)
	req.Host = "127.0.0.1"
	open.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("a proxy with no secret took a request: %d", w.Code)
	}
}

func TestTheProxySecretIsMadeOnceAndKept(t *testing.T) {
	t.Parallel()
	s := Store{Dir: filepath.Join(t.TempDir(), "auth")}
	if _, err := s.ProxySecret("lab"); !errors.Is(err, ErrNoProfile) {
		t.Fatalf("secret of no profile: %v", err)
	}
	if err := s.Save("lab", Profile{ClientID: "cli"}); err != nil {
		t.Fatal(err)
	}

	first, err1 := s.ProxySecret("lab")
	again, err2 := s.ProxySecret("lab")

	if err1 != nil || err2 != nil || len(first) < 40 || again != first {
		t.Errorf("secrets %q %q, %v %v; want one long secret, kept", first, again, err1, err2)
	}
}

func TestProxiesThatStartTogetherGetOneSecret(t *testing.T) {
	t.Parallel()
	s := Store{Dir: filepath.Join(t.TempDir(), "auth")}
	if err := s.Save("lab", Profile{ClientID: "cli"}); err != nil {
		t.Fatal(err)
	}

	secrets := make([]string, 16)
	var wg sync.WaitGroup
	for i := range secrets {
		wg.Go(func() { secrets[i], _ = s.ProxySecret("lab") })
	}
	wg.Wait()

	if slices.Sort(secrets); secrets[0] == "" || len(slices.Compact(secrets)) != 1 {
		t.Errorf("secrets = %q, want one for all", secrets)
	}
}

func TestANewSignInOutlivesARefreshOfTheOldOne(t *testing.T) {
	t.Parallel()
	s := Store{Dir: filepath.Join(t.TempDir(), "auth")}
	if err := s.Save("lab", Profile{ClientID: "old"}); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		// The test holds the lock and writes, as a refresh does.
		unlock, err := s.lock("lab")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := s.Save("lab", Profile{ClientID: "new"}); err != nil {
				t.Error(err)
			}
		})
		if err := s.write("lab", Profile{ClientID: "old"}); err != nil {
			t.Error(err)
		}
		unlock()
		wg.Wait()

		if p, err := s.Load("lab"); err != nil || p.ClientID != "new" {
			t.Fatalf("profile = %+v, %v, want the new sign-in", p, err)
		}
	}
}

func TestAFolderThatOthersCanReadIsRefused(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "open")
	// A folder that the group can read.
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	err := Store{Dir: dir}.Save("lab", Profile{})

	if err == nil || !strings.Contains(err.Error(), "chmod 700") {
		t.Errorf("err = %v", err)
	}
}
