package portal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"

	"github.com/Altirix/switchboard/internal/guard"
)

// This file makes the pages of a peer on the hub (docs/design.md, section 12.7). The hub asks a peer for a page as
// data, and renders it with its own templates. A peer's HTML never reaches the portal's origin.

const (
	// HeaderPage asks a portal for a page as data. Only a request with the hub's token gets it.
	HeaderPage = "X-Switchboard-Page"
	// pageType is the type of a page as data.
	pageType = "application/vnd.switchboard.page+json"
	// maxPage is the largest page as data that the hub reads.
	maxPage = 8 << 20
)

// pageData is a page as data: what render would show, without the parts of the hub's own (the user, the form token
// and the host switch).
type pageData struct {
	Status    int             `json:"status"`
	Name      string          `json:"name"`
	Title     string          `json:"title"`
	Nav       string          `json:"nav"`
	Host      string          `json:"host"`
	Samples   bool            `json:"samples"`
	Units     bool            `json:"units"`
	Changes   bool            `json:"changes"`
	Branches  bool            `json:"branches"`
	Evidence  bool            `json:"evidence"`
	Views     bool            `json:"views"`
	Endpoints bool            `json:"endpoints"`
	Data      json.RawMessage `json:"data"`
}

// pageTypes gives, for each page that a peer may send as data, a new value of its data's type. A page whose data
// is not here is not passed on.
var pageTypes = map[string]func() any{
	"notfound":   func() any { return new(string) },
	"sessions":   func() any { return new(sessionsView) },
	"session":    func() any { return new(sessionPage) },
	"projects":   func() any { return new(projectsPage) },
	"newproject": func() any { return new(newProjectPage) },
	"project":    func() any { return new(projectPage) },
	"kinds":      func() any { return new(kindsPage) },
	"audit":      func() any { return new(auditPage) },
	"drain":      func() any { return new(drainView) },
	"branches":   func() any { return new(branchesPage) },
	"changes":    func() any { return new(changesPage) },
	"evidence":   func() any { return new(evidencePage) },
	"samples":    func() any { return new(samplesPage) },
	"sample":     func() any { return new(samplePage) },
	"units":      func() any { return new(unitsPage) },
	"resources":  func() any { return new(resourcesPage) },
	"views":      func() any { return new(viewsPage) },
	"view":       func() any { return new(viewRow) },
	"render":     func() any { return new(renderView) },
	"display":    func() any { return new(displayPage) },
}

// wantsData reports whether a request asks for a page as data. Only the hub may ask.
func wantsData(r *http.Request) bool {
	return viaHub(r.Context()) && r.Header.Get(HeaderPage) == "data"
}

// writeData writes a page as data, for the hub.
func writeData(w http.ResponseWriter, status int, v view, name string) {
	raw, err := json.Marshal(v.Data)
	if err == nil {
		raw, err = json.Marshal(pageData{
			Status: status, Name: name, Title: v.Title, Nav: v.Nav, Host: v.Host, Samples: v.Samples, Units: v.Units,
			Changes: v.Changes, Branches: v.Branches, Evidence: v.Evidence, Views: v.Views, Endpoints: v.Endpoints, Data: raw,
		})
	}
	if err != nil {
		http.Error(w, "The page could not be made: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", pageType)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

// decodePage reads a page as data into the page's own type. It refuses a page that the hub does not know.
func decodePage(raw []byte) (pageData, any, error) {
	var pd pageData
	if err := json.Unmarshal(raw, &pd); err != nil {
		return pageData{}, nil, refusedAnswerError{"a page that is not valid data"}
	}
	newData, ok := pageTypes[pd.Name]
	if !ok || pd.Status < 200 || pd.Status > 599 {
		return pageData{}, nil, refusedAnswerError{fmt.Sprintf("a page %q with the status %d", pd.Name, pd.Status)}
	}
	data := newData()
	if err := json.Unmarshal(pd.Data, data); err != nil {
		return pageData{}, nil, refusedAnswerError{"page " + pd.Name + " with data that is not valid"}
	}
	return pd, data, nil
}

// pageHTML renders a peer's page with the hub's templates, as the hub's user sees it.
func (p *Portal) pageHTML(r *http.Request, pd pageData, data any) ([]byte, error) {
	if v := reflect.ValueOf(data); v.Kind() == reflect.Pointer {
		data = v.Elem().Interface()
	}
	v := p.view(r, pd.Title, pd.Nav, data)
	v.Host, v.Samples, v.Units, v.Changes, v.Branches = pd.Host, pd.Samples, pd.Units, pd.Changes, pd.Branches
	v.Evidence, v.Views, v.Endpoints = pd.Evidence, pd.Views, pd.Endpoints
	var buf bytes.Buffer
	if err := p.pages.byName[pd.Name].ExecuteTemplate(&buf, "layout", v); err != nil {
		return nil, refusedAnswerError{"page " + pd.Name + " that the hub cannot make: " + err.Error()}
	}
	return buf.Bytes(), nil
}

// writePage writes a page that the caller made, with the portal's headers of a page.
func writePage(w http.ResponseWriter, status int, page []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(page)
}

// renderPeerPage renders a peer's page as data with the hub's templates, in place of the peer's answer. It reads at
// most maxPage bytes.
func (p *Portal) renderPeerPage(resp *http.Response) error {
	raw, err := guard.ReadAll(resp.Body, maxPage)
	_ = resp.Body.Close()
	if errors.Is(err, guard.ErrTooLarge) {
		return refusedAnswerError{"a page over " + strconv.Itoa(maxPage) + " bytes"}
	}
	if err != nil {
		return err
	}
	pd, data, err := decodePage(raw)
	if err != nil {
		return err
	}
	page, err := p.pageHTML(resp.Request, pd, data)
	if err != nil {
		return err
	}
	resp.StatusCode, resp.Status = pd.Status, ""
	resp.Header.Set("Content-Type", "text/html; charset=utf-8")
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Set("Content-Length", strconv.Itoa(len(page)))
	resp.ContentLength = int64(len(page))
	resp.Body = io.NopCloser(bytes.NewReader(page))
	return nil
}
