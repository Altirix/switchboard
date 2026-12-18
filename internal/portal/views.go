package portal

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the Views pages: the live display of a kind's servers (docs/design.md, section 12.6). A display runs
// on its own host, behind the edge, and the portal embeds it. A display may also be one for each session: at an
// address with the session in it, or in a sidecar of the session, which the portal passes the requests on to.

// viewRow is a card of the Views page.
type viewRow struct {
	Kind string
	*gateway.ViewConfig
	Sessions []gateway.SessionInfo
	// Live holds the sessions that have a display, when the view is one for each session.
	Live []gateway.SessionInfo
}

// displayCSP is the Content-Security-Policy of a sidecar's display. noVNC sets styles of its own, loads images from
// data and blob addresses, and opens a WebSocket to the portal. Only the portal's own pages may frame it.
const displayCSP = "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self'; " +
	"connect-src 'self'; frame-ancestors 'self'; form-action 'none'; base-uri 'self'"

// hasDisplay reports whether a session can have a display: it did not start to end.
func hasDisplay(s gateway.SessionInfo) bool {
	return slices.Contains([]gateway.State{gateway.StateNew, gateway.StateBound, gateway.StateBroken}, s.State)
}

// viewKinds gives the kinds with a view, sorted by name.
func (p *Portal) viewKinds() []viewRow {
	sessions := p.srv.Sessions("")
	var rows []viewRow
	for _, k := range p.srv.Kinds() {
		if k.View == nil {
			continue
		}
		row := viewRow{Kind: k.Name, ViewConfig: k.View}
		for _, s := range sessions {
			if s.Kind != k.Name {
				continue
			}
			row.Sessions = append(row.Sessions, s)
			if k.View.PerSession() && hasDisplay(s) {
				row.Live = append(row.Live, s)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// viewOf gives the view of a kind, or nil.
func (p *Portal) viewOf(kind string) *gateway.ViewConfig {
	for _, k := range p.srv.Kinds() {
		if k.Name == kind {
			return k.View
		}
	}
	return nil
}

// frameSources gives the origins of the views, for the Content-Security-Policy's frame-src. A sidecar's display is
// the portal's own.
func frameSources(cfg gateway.Config) string {
	var origins []string
	for _, k := range cfg.Kinds {
		if k.View == nil || k.View.Type != gateway.ViewVNC {
			continue
		}
		o := "'self'"
		if k.View.Sidecar == "" {
			u, _ := url.Parse(k.View.SessionURL("p", "s")) // The config checked it.
			o = u.Scheme + "://" + u.Host
		}
		if !slices.Contains(origins, o) {
			origins = append(origins, o)
		}
	}
	slices.Sort(origins)
	return strings.Join(origins, " ")
}

func (p *Portal) viewsPage(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusOK, "views", "Views", "views", map[string]any{"Views": p.viewKinds()})
}

func (p *Portal) viewPage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("kind")
	for _, v := range p.viewKinds() {
		if v.Kind == name && v.Type == gateway.ViewRender {
			p.renderPage(w, r, v.Kind)
			return
		}
		if v.Kind == name {
			p.render(w, r, http.StatusOK, "view", v.Kind, "views", v)
			return
		}
	}
	p.notFoundView(w, r)
}

func (p *Portal) notFoundView(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusNotFound, "notfound", "Not found", "views", "That view does not exist.")
}

// sessionView gives the view of a kind and one of its sessions that has a display.
func (p *Portal) sessionView(kind, session string) (viewRow, gateway.SessionInfo, bool) {
	for _, v := range p.viewKinds() {
		if v.Kind != kind {
			continue
		}
		for _, s := range v.Live {
			if s.Session == session {
				return v, s, true
			}
		}
	}
	return viewRow{}, gateway.SessionInfo{}, false
}

// displayRoot is the portal's path of a session's sidecar display.
func (p *Portal) displayRoot(kind, session string) string {
	return p.link("/views/" + kind + "/" + session + "/display")
}

// sessionViewPage shows the display of one session.
func (p *Portal) sessionViewPage(w http.ResponseWriter, r *http.Request) {
	v, s, ok := p.sessionView(r.PathValue("kind"), r.PathValue("session"))
	if !ok {
		p.notFoundView(w, r)
		return
	}
	src := v.SessionURL(s.Project, s.Session)
	if v.Sidecar != "" {
		root := p.displayRoot(v.Kind, s.Session)
		src = root + "/" + v.Page(strings.TrimPrefix(root, "/"))
	}
	p.render(w, r, http.StatusOK, "display", v.Kind+" · "+s.Client, "views", map[string]any{"View": v, "S": s, "URL": src})
}

// display passes a request of a session's display on to the socket of the session's sidecar. The WebSocket of the
// display must come from the portal's own page, as a change must.
func (p *Portal) display(w http.ResponseWriter, r *http.Request) {
	v, s, ok := p.sessionView(r.PathValue("kind"), r.PathValue("session"))
	root := p.displayRoot(v.Kind, s.Session)
	rest, under := strings.CutPrefix(r.URL.EscapedPath(), root)
	if !ok || v.Sidecar == "" || !under || !strings.HasPrefix(rest, "/") {
		p.notFoundView(w, r)
		return
	}
	if r.Header.Get("Upgrade") != "" {
		origin := r.Header.Get("Origin")
		if origin == "" {
			http.Error(w, "Refused: a WebSocket to a display needs the Origin header.", http.StatusForbidden)
			return
		}
		if err := sameSite(r, origin); err != nil {
			http.Error(w, "Refused: "+err.Error(), http.StatusForbidden)
			return
		}
	}
	target, _ := url.Parse("http://display" + rest) // rest is a part of the request's own path, which parsed.
	sock := gateway.SidecarSocket(p.stateDir, s.Session, v.Sidecar)
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", "display"
			pr.Out.URL.Path, pr.Out.URL.RawPath = target.Path, target.RawPath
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
			// The portal sets the headers that protect its origin. A sidecar sets no cookie on it.
			for _, h := range []string{"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy", "Set-Cookie"} {
				resp.Header.Del(h)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				p.opt.Log.Warn("portal display", "session", s.Session, "sidecar", v.Sidecar, "error", err.Error())
			}
			http.Error(w, "The display does not answer. Its sidecar may not run yet.", http.StatusBadGateway)
		},
	}
	w.Header().Set("Content-Security-Policy", displayCSP)
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	proxy.ServeHTTP(w, r)
}

func (p *Portal) viewRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET "+h+"/views", p.viewsPage)
	m.HandleFunc("GET "+h+"/views/{kind}", p.viewPage)
	m.HandleFunc("GET "+h+"/views/{kind}/{session}", p.sessionViewPage)
	// One pattern for the display, as a pattern with "display" in it would conflict with the images of a render.
	m.HandleFunc("GET "+h+"/views/{kind}/{session}/{rest...}", p.display)
	p.renderRoutes(m, h)
}
