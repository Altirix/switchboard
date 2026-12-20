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
