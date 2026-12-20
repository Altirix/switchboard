package signin

import (
	"context"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// This file is a local proxy for a client that speaks MCP over HTTP but cannot sign in. The client sends its
// requests to the proxy on a loopback address. The proxy adds a fresh access token, and passes them on to the edge.

// Proxy gives the handler of the proxy. upstream is the edge's address, such as https://edge.example/sb. token gives
// a fresh access token for each request.
func Proxy(upstream *url.URL, token func(context.Context) (string, error)) http.Handler {
	base := strings.TrimSuffix(upstream.Path, "/")
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.URL.Path = base + pr.In.URL.Path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = upstream.Host
			// The client's own cookies and identity headers never reach the edge. Its Authorization is replaced below.
			for _, h := range []string{"Cookie", "X-Switchboard-User", "X-Switchboard-Grant", "X-Switchboard-Identity", "X-Switchboard-Scope"} {
				pr.Out.Header.Del(h)
			}
		},
		// MCP streams its answers: pass each part on at once.
		FlushInterval: -1,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t, err := token(r.Context())
		if err != nil {
			http.Error(w, "switchboard auth proxy: "+err.Error(), http.StatusUnauthorized)
			return
		}
		// This replaces the client's own Authorization.
		r.Header.Set("Authorization", "Bearer "+t)
		rp.ServeHTTP(w, r)
	})
}
