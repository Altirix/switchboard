package portal

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the Views pages: the live display of a kind's servers (docs/design.md, section 12.6). The display
// runs on its own host, behind the edge. The portal only embeds it.

// viewRow is a card of the Views page.
type viewRow struct {
	Kind string
	gateway.ViewConfig
	Sessions []gateway.SessionInfo
}

// viewKinds gives the kinds with a view, sorted by name.
func (p *Portal) viewKinds() []viewRow {
	sessions := p.srv.Sessions("")
	var rows []viewRow
	for _, k := range p.srv.Kinds() {
		if k.View == nil {
			continue
		}
		row := viewRow{Kind: k.Name, ViewConfig: *k.View}
		for _, s := range sessions {
			if s.Kind == k.Name {
				row.Sessions = append(row.Sessions, s)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// frameSources gives the origins of the views, for the Content-Security-Policy's frame-src.
func frameSources(cfg gateway.Config) string {
	var origins []string
	for _, k := range cfg.Kinds {
		if k.View == nil || k.View.Type != gateway.ViewVNC {
			continue
		}
		u, _ := url.Parse(k.View.URL) // The config checked it.
		if o := u.Scheme + "://" + u.Host; !slices.Contains(origins, o) {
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
	p.render(w, r, http.StatusNotFound, "notfound", "Not found", "views", "That view does not exist.")
}

func (p *Portal) viewRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET "+h+"/views", p.viewsPage)
	m.HandleFunc("GET "+h+"/views/{kind}", p.viewPage)
	p.renderRoutes(m, h)
}
