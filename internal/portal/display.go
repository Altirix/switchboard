package portal

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
)

// This file is the display of a view from a sidecar (docs/design.md, section 12.6). The server of a session can
// change the sidecar's socket, as both run as one user and share the socket folder. So the portal trusts only the
// bytes of the WebSocket from the socket. The page comes from view.web, a folder of the gateway's config, and runs in
// a sandbox (displaypage.go). The portal's page around it holds the WebSocket and passes the bytes on (portal.js).

// errNotUpgraded is the error of a sidecar that does not take the WebSocket.
var errNotUpgraded = errors.New("the sidecar did not switch to the WebSocket")

// display serves the display of a session: its WebSocket from the sidecar, and its page from view.web.
func (p *Portal) display(w http.ResponseWriter, r *http.Request) {
	v, s, ok := p.sessionView(r.PathValue("kind"), r.PathValue("session"))
	root := p.displayRoot(v.Kind, s.Session)
	rest, under := strings.CutPrefix(r.URL.EscapedPath(), root)
	if !ok || v.Sidecar == "" || !under || !strings.HasPrefix(rest, "/") {
		p.notFoundView(w, r)
		return
	}
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	if rest == "/websockify" {
		p.displaySocket(w, r, s.Session, v.Sidecar)
		return
	}
	p.displayFile(w, r, v.Web, rest)
}

// hasToken reports whether a header of r lists token, as Connection does.
func hasToken(r *http.Request, header, token string) bool {
	for _, line := range r.Header.Values(header) {
		for t := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// displaySocket passes the WebSocket of a display on to the socket of the session's sidecar. The WebSocket must come
// from the portal's own page, as a change must. No other answer of the sidecar reaches the browser.
func (p *Portal) displaySocket(w http.ResponseWriter, r *http.Request, session, sidecar string) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || !hasToken(r, "Connection", "upgrade") {
		p.notFoundView(w, r)
		return
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		http.Error(w, "Refused: a WebSocket to a display needs the Origin header.", http.StatusForbidden)
		return
	}
	if err := sameSite(r, origin); err != nil {
		http.Error(w, "Refused: "+err.Error(), http.StatusForbidden)
		return
	}
	proxy := sidecarProxy(func(ctx context.Context) (net.Conn, error) {
		// The sidecar's socket is on the gateway's host, or on a remote runner's host over its stream.
		return p.srv.DialSidecar(ctx, session, sidecar)
	}, func(err error) {
		p.opt.Log.Warn("portal display", "session", session, "sidecar", sidecar, "error", err.Error())
	})
	proxy.ServeHTTP(finalAnswer{w}, r)
}

// sidecarProxy passes a WebSocket on to the sidecar that dial reaches. It gives the sidecar nothing of who the owner
// is, or of the hub, and takes only the headers of the WebSocket from it. warn gets each failure.
func sidecarProxy(dial func(context.Context) (net.Conn, error), warn func(error)) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.URL.Path, pr.Out.URL.RawPath = "http", "display", "/websockify", ""
			pr.Out.Host = "localhost"
			pr.Out.Header = onlyHeaders(pr.Out.Header, toSocketHeaders)
		},
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusSwitchingProtocols {
				return errNotUpgraded
			}
			resp.Header = onlyHeaders(resp.Header, socketHeaders)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				warn(err)
			}
			http.Error(w, "The display does not answer. Its sidecar may not run yet.", http.StatusBadGateway)
		},
	}
}

// displayFile serves the page of a display, from view.web. rest is the escaped path under the display's folder. The
// page holds all that it needs (displaypage.go), so no other file has an address: the portal serves no script of
// view.web on its own origin.
func (p *Portal) displayFile(w http.ResponseWriter, r *http.Request, web, rest string) {
	name, err := url.PathUnescape(strings.TrimPrefix(rest, "/"))
	if err != nil || !strings.EqualFold(path.Ext(name), ".html") {
		p.notFoundView(w, r)
		return
	}
	dir, err := os.OpenRoot(web)
	if err != nil {
		p.opt.Log.Warn("portal display", "web", web, "error", err.Error())
		p.notFoundView(w, r)
		return
	}
	defer func() { _ = dir.Close() }()
	if fi, err := dir.Stat(path.Clean(name)); err != nil || !fi.Mode().IsRegular() {
		p.notFoundView(w, r)
		return
	}
	page, csp, err := displayPageOf(dir, path.Clean(name))
	if err != nil {
		p.opt.Log.Warn("portal display", "web", web, "error", err.Error())
		http.Error(w, "The portal cannot make the display's page: a file of view.web is missing or too large. The log names it.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(page))
}
