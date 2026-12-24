package portal

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the Views pages: the live display of a kind's servers (docs/design.md, section 12.6). A display runs
// on its own host, behind the edge, and the portal embeds it. A display may also be one for each session: at an
// address with the session in it, or from a sidecar of the session: see display.go.

// viewRow is a card of the Views page.
type viewRow struct {
	Kind string
	*gateway.ViewConfig
	Sessions []gateway.SessionInfo
	// Live holds the sessions that have a display, when the view is one for each session.
	Live []gateway.SessionInfo
}

// hasDisplay reports whether a session can have a display: it did not start to end.
func hasDisplay(s gateway.SessionInfo) bool {
	return slices.Contains([]gateway.State{gateway.StateNew, gateway.StateBound, gateway.StateBroken}, s.State)
}

// add takes a session of any kind, and keeps it when its kind is the row's.
func (row *viewRow) add(s gateway.SessionInfo) {
	if s.Kind != row.Kind {
		return
	}
	row.Sessions = append(row.Sessions, s)
	if row.PerSession() && hasDisplay(s) {
		row.Live = append(row.Live, s)
	}
}

// selfOrigin is the portal's own origin in a Content-Security-Policy.
const selfOrigin = "'self'"

// viewOrigin gives the origin that a page frames for a view: the portal's own for a sidecar's display, and "" for a
// view without a frame or with no valid address.
func viewOrigin(v *gateway.ViewConfig) string {
	if v == nil || v.Type != gateway.ViewVNC {
		return ""
	}
	if v.Sidecar != "" {
		return selfOrigin
	}
	u, err := url.Parse(v.SessionURL("p", "s"))
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// frameSources gives the origins of the views, for the Content-Security-Policy's frame-src.
func frameSources(cfg gateway.Config) []string {
	var origins []string
	for _, k := range cfg.Kinds {
		if o := viewOrigin(k.View); o != "" {
			origins = append(origins, o)
		}
	}
	slices.Sort(origins)
	return slices.Compact(origins)
}

// viewsPage is the data of the Views page: the views of the hosts that it lists, whether they are all the lab's
// hosts, and the hub.
type viewsPage struct {
	Views []labView
	All   bool
	Hub   string
}

func (p *Portal) viewsPage(w http.ResponseWriter, r *http.Request) {
	hosts, all := p.labHosts(r.Context())
	p.render(w, r, http.StatusOK, "views", "Views", "views", viewsPage{
		Views: labViews(hosts), All: all, Hub: hubOfContext(r.Context()).Hub,
	})
}

func (p *Portal) viewPage(w http.ResponseWriter, r *http.Request) {
	row := viewRow{Kind: r.PathValue("kind")}
	row.ViewConfig = p.kind(row.Kind).View
	switch {
	case row.ViewConfig == nil:
		p.notFoundView(w, r)
	case row.Type == gateway.ViewRender:
		p.renderPage(w, r, row.Kind)
	default:
		for _, s := range p.srv.Sessions("") {
			row.add(s)
		}
		p.render(w, r, http.StatusOK, "view", row.Kind, "views", row)
	}
}

func (p *Portal) notFoundView(w http.ResponseWriter, r *http.Request) {
	p.missing(w, r, http.StatusNotFound, "views", "That view does not exist.")
}

// sessionView gives the view of a kind and one of its sessions that has a display.
func (p *Portal) sessionView(kind, session string) (viewRow, gateway.SessionInfo, bool) {
	v := viewRow{Kind: kind, ViewConfig: p.kind(kind).View}
	s, err := p.srv.SessionByID(session)
	ok := err == nil && s.Kind == kind && v.ViewConfig != nil && v.PerSession() && hasDisplay(s)
	return v, s, ok
}

// displayRoot is the portal's path of a session's sidecar display.
func (p *Portal) displayRoot(kind, session string) string {
	return p.link("/views/" + kind + "/" + session + "/display")
}

// displayPage is the data of a session's display: its view, the session, and the address of the display's page.
type displayPage struct {
	View viewRow
	S    gateway.SessionInfo
	URL  string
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
	p.render(w, r, http.StatusOK, "display", v.Kind+" · "+s.Client, "views", displayPage{View: v, S: s, URL: src})
}

func (p *Portal) viewRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET "+h+"/views", p.viewsPage)
	m.HandleFunc("GET "+h+"/views/{kind}", p.viewPage)
	m.HandleFunc("GET "+h+"/views/{kind}/{session}", p.sessionViewPage)
	// One pattern for the display, as a pattern with "display" in it would conflict with the images of a render.
	m.HandleFunc("GET "+h+"/views/{kind}/{session}/{rest...}", p.display)
	p.renderRoutes(m, h)
}
