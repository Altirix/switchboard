// Package gatewaytest helps tests that drive a gateway over HTTP. Its client names each session by its public
// handle, as the work tree, the records and the portal do, and keeps the secret Mcp-Session-Id to itself.
package gatewaytest

import (
	"cmp"
	"net/http"
	"strings"
	"sync"
)

const header = "Mcp-Session-Id"

// Client wraps c. A reply's Mcp-Session-Id comes back as the session's handle. A request with a handle that the
// client got sends the session's secret id. Any other id goes out as it is, so a test can still send a handle alone.
func Client(c *http.Client) *http.Client {
	out := *c
	out.Transport = &transport{next: cmp.Or(c.Transport, http.DefaultTransport), secrets: map[string]string{}}
	return &out
}

type transport struct {
	next    http.RoundTripper
	mu      sync.Mutex
	secrets map[string]string
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	secret, ok := t.secrets[r.Header.Get(header)]
	t.mu.Unlock()
	if ok {
		r = r.Clone(r.Context())
		r.Header.Set(header, secret)
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if secret := resp.Header.Get(header); secret != "" {
		handle, _, _ := strings.Cut(secret, ".")
		t.mu.Lock()
		t.secrets[handle] = secret
		t.mu.Unlock()
		resp.Header.Set(header, handle)
	}
	return resp, nil
}
