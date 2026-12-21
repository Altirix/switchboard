package portal

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"slices"
	"testing"
)

// statusesOf gives each informational status that the hub answers to GET path, with its headers.
func statusesOf(t *testing.T, e *env, path string) map[int]textproto.MIMEHeader {
	t.Helper()
	got := map[int]textproto.MIMEHeader{}
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, h textproto.MIMEHeader) error { got[code] = h; return nil },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.web.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(HeaderUser, e.user)
	resp, err := e.web.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if b, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK || string(b) != "{}" {
		t.Fatalf("GET %s = %d %q, %v", path, resp.StatusCode, b, err)
	}
	return got
}

func TestTheHubPassesOnNoInformationalAnswerOfAPeer(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "<https://evil.example/x.js>; rel=preload; as=script")
		w.Header().Set("Set-Cookie", "sso=the-peers-choice; Path=/")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	})

	if got := statusesOf(t, hub, "/rea/api/v1/kinds"); len(got) != 0 {
		t.Errorf("the hub passed on informational answers of the peer: %v", got)
	}
}

func TestAPeerGetsNoIdentityOfTheEdge(t *testing.T) {
	t.Parallel()
	got := make(chan http.Header, 1)
	hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header
		w.WriteHeader(http.StatusOK)
	})

	hub.do(http.MethodGet, "/rea/sessions", nil, map[string]string{
		"X-Forwarded-Access-Token": "the-owners-token", "Cf-Access-Jwt-Assertion": "the-owners-jwt", "If-None-Match": `"a"`,
	})

	h := <-got
	if h.Get("X-Forwarded-Access-Token") != "" || h.Get("Cf-Access-Jwt-Assertion") != "" {
		t.Errorf("the peer got the owner's sign-in: %v", h)
	}
	if h.Get(HeaderUser) != hub.user || h.Get("If-None-Match") != `"a"` {
		t.Errorf("the peer lacks a header that it needs: %v", h)
	}
}

func TestASidecarGetsAndGivesOnlyTheHeadersOfAWebSocket(t *testing.T) {
	t.Parallel()
	got := make(chan http.Header, 1)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header
		w.Header().Set("Link", "<https://evil.example/x.js>; rel=preload; as=script")
		w.WriteHeader(http.StatusEarlyHints)
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: a\r\nStrict-Transport-Security: max-age=1\r\nClear-Site-Data: \"*\"\r\n\r\n")
		_ = rw.Flush()
	}))
	t.Cleanup(sidecar.Close)
	proxy := sidecarProxy(func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", sidecar.Listener.Addr().String())
	}, func(err error) { t.Error(err) })
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxy.ServeHTTP(finalAnswer{w}, r) }))
	t.Cleanup(web.Close)
	hints := false
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(int, textproto.MIMEHeader) error { hints = true; return nil },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, web.URL+"/websockify", nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Key": "k", "Cookie": "sso=secret",
		HeaderUser: "owner", "X-Forwarded-Access-Token": "the-owners-token",
	} {
		req.Header.Set(k, v)
	}

	resp, err := web.Client().Do(req)

	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != "a" || hints {
		t.Errorf("upgrade = %d %v, informational answer %v", resp.StatusCode, resp.Header, hints)
	}
	for _, h := range []string{"Link", "Strict-Transport-Security", "Clear-Site-Data"} {
		if resp.Header.Get(h) != "" {
			t.Errorf("the sidecar set %s on the portal", h)
		}
	}
	// Accept-Encoding is of the proxy's own client.
	want := []string{"Accept-Encoding", "Connection", "Sec-Websocket-Key", "Upgrade"}
	var names []string
	for name := range <-got {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Errorf("the sidecar got the headers %q, want %q", names, want)
	}
}
