package signin

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// This file is a local proxy for a client that speaks MCP over HTTP but cannot sign in. The client sends its
// requests to the proxy on a loopback address. The proxy adds a fresh access token, and passes them on to the edge.
//
// Others can reach a loopback address too. Another user of the machine can connect to it, and so can a web page
// through DNS rebinding. So the proxy takes a request only when its path starts with the profile's secret, and its
// Host is a loopback name.

// Proxy gives the handler of the proxy. upstream is the edge's address, such as https://edge.example/sb. Each path
// must start with /<secret>; the rest of the path goes on to the edge. token gives a fresh access token for each
// request.
func Proxy(upstream *url.URL, secret string, token func(context.Context) (string, error)) http.Handler {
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
		if !loopbackHost(r.Host) {
			http.Error(w, "switchboard auth proxy: the Host must be a loopback address", http.StatusMisdirectedRequest)
			return
		}
		rest, ok := cutSecret(r.URL.Path, secret)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if !cleanRest(rest) {
			// The edge could read ".." as another path than the client's upstream, with the user's token.
			http.Error(w, "switchboard auth proxy: the path has a . or .. part", http.StatusBadRequest)
			return
		}
		r.URL.Path, r.URL.RawPath = rest, ""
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

// cutSecret gives the path after /<secret>, or false when the path does not start with it.
func cutSecret(path, secret string) (string, bool) {
	first, rest, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if secret == "" || subtle.ConstantTimeCompare([]byte(first), []byte(secret)) != 1 {
		return "", false
	}
	return "/" + rest, true
}

// loopbackHost reports whether a Host header names a loopback address, with or without a port.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return isLoopback(host)
}

// cleanRest reports whether a path has no "." or ".." part.
func cleanRest(path string) bool {
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
