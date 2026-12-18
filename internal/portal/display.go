package portal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the display of a view from a sidecar (docs/design.md, section 12.6). The server of a session can
// change the sidecar's socket, as both run as one user and share the socket folder. So the portal trusts only the
// bytes of the WebSocket from the socket. The page and its files come from view.web, a folder of the gateway's
// config.

// maxDisplayPage is the largest HTML page of view.web that the portal serves. It reads each page whole, to allow
// its inline scripts.
const maxDisplayPage = 1 << 20

// errNotUpgraded is the error of a sidecar that does not take the WebSocket.
var errNotUpgraded = errors.New("the sidecar did not switch to the WebSocket")

// inlineScript finds the scripts of a page, with their attributes and their text.
var inlineScript = regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script\s*>`)

// scriptSource finds a src attribute.
var scriptSource = regexp.MustCompile(`(?i)\bsrc\s*=`)

// displayCSP is the Content-Security-Policy of a display's file. noVNC sets styles of its own, loads images from
// data and blob addresses, and opens a WebSocket to the portal. Only the portal's own pages may frame it. A page of
// view.web may run its own inline scripts, by their hashes, and no other inline script.
func displayCSP(hashes []string) string {
	var scripts strings.Builder
	scripts.WriteString("'self'")
	for _, h := range hashes {
		scripts.WriteString(" 'sha256-" + h + "'")
	}
	return "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src " + scripts.String() +
		"; connect-src 'self'; frame-ancestors 'self'; form-action 'none'; base-uri 'self'"
}

// scriptHashes gives the SHA-256 of each inline script of a page, in base64.
func scriptHashes(page []byte) []string {
	var out []string
	for _, m := range inlineScript.FindAllSubmatch(page, -1) {
		if scriptSource.Match(m[1]) {
			continue
		}
		sum := sha256.Sum256(m[2])
		out = append(out, base64.StdEncoding.EncodeToString(sum[:]))
	}
	return out
}

// display serves the display of a session: its WebSocket from the sidecar, and each other path from view.web.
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
	sock := gateway.SidecarSocket(p.stateDir, session, sidecar)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.URL.Path, pr.Out.URL.RawPath = "http", "display", "/websockify", ""
			pr.Out.Host = "localhost"
			// The sidecar needs nothing of who the owner is, or of the hub.
			for _, h := range []string{"Cookie", "Authorization", HeaderUser, HeaderHub, HeaderHosts, HeaderRequest} {
				pr.Out.Header.Del(h)
			}
		},
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusSwitchingProtocols {
				return errNotUpgraded
			}
			// The portal sets the headers that protect its origin. A sidecar sets no cookie on it.
			for _, h := range []string{"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy", "Set-Cookie"} {
				resp.Header.Del(h)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				p.opt.Log.Warn("portal display", "session", session, "sidecar", sidecar, "error", err.Error())
			}
			http.Error(w, "The display does not answer. Its sidecar may not run yet.", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

// displayFile serves a file of view.web. rest is the escaped path under the display's folder. A folder, a link out
// of view.web and a missing file are not found.
func (p *Portal) displayFile(w http.ResponseWriter, r *http.Request, web, rest string) {
	name, err := url.PathUnescape(strings.TrimPrefix(rest, "/"))
	if err != nil || name == "" {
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
	f, err := dir.Open(path.Clean(name))
	if err != nil {
		p.notFoundView(w, r)
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		p.notFoundView(w, r)
		return
	}
	var content io.ReadSeeker = f
	var hashes []string
	if strings.EqualFold(path.Ext(name), ".html") {
		page, err := io.ReadAll(io.LimitReader(f, maxDisplayPage+1))
		if err != nil || len(page) > maxDisplayPage {
			http.Error(w, "The display's page is too large, or the portal cannot read it.", http.StatusInternalServerError)
			return
		}
		content, hashes = bytes.NewReader(page), scriptHashes(page)
	}
	w.Header().Set("Content-Security-Policy", displayCSP(hashes))
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), content)
}
