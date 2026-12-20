package portal

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

// This file is the samples of the portal: the API, the pages and their routes (docs/portal.md).

func (p *Portal) apiSamples(w http.ResponseWriter, r *http.Request) {
	list, err := p.samplesOf(r.PathValue("project"))
	answer(w, http.StatusOK, orEmpty(list), err)
}

// storeProject checks that a project exists and that its kind has the store capability. It gives the project's
// stored name: a caller uses it in place of the request's, so that no request value builds a path.
func (p *Portal) storeProject(name string) (string, error) {
	pr, err := p.project(name)
	if err == nil && !p.stores[pr.Kind] {
		err = fmt.Errorf("%w with samples: the kind %s has no store", errNoProject, pr.Kind)
	}
	return pr.Name, err
}

func (p *Portal) samplesOf(project string) ([]store.Sample, error) {
	project, err := p.storeProject(project)
	if err != nil {
		return nil, err
	}
	return p.store.List(project)
}

// sampleChange runs fn on a sample of a known project, and audits it.
// fn gets the project's stored name.
func (p *Portal) sampleChange(r *http.Request, project, action, name string, fn func(project string) error) error {
	project, err := p.storeProject(project)
	if err != nil {
		return err
	}
	return p.record(r, gateway.AuditEntry{Project: project, Action: action, Target: name}, "refused", fn(project))
}

// upload streams a body into the store and audits it.
func (p *Portal) upload(r *http.Request, project, name string, body io.Reader) (store.Sample, []string, error) {
	project, err := p.storeProject(project)
	if err != nil {
		return store.Sample{}, nil, err
	}
	x, same, err := p.store.Put(project, name, user(r.Context()), body)
	e := gateway.AuditEntry{Project: project, Action: "sample.upload", Target: name}
	if err == nil {
		e.Detail = fmt.Sprintf("sha256 %s, %d bytes", x.SHA256, x.Size)
		defer p.buildOnUpload(project, name)
	}
	return x, same, p.record(r, e, "refused", err)
}

func (p *Portal) apiUpload(w http.ResponseWriter, r *http.Request) {
	x, same, err := p.upload(r, r.PathValue("project"), r.PathValue("name"), r.Body)
	answer(w, http.StatusCreated, map[string]any{"sample": x, "sameContent": same}, err)
}

// sampleUpdate is the body of a PATCH: a field that is missing is kept.
type sampleUpdate struct {
	Tags  []string `json:"tags"`
	Notes *string  `json:"notes"`
}

func (p *Portal) updateSample(r *http.Request, project, name string, u sampleUpdate) (x store.Sample, err error) {
	err = p.sampleChange(r, project, "sample.tag", name, func(project string) (err error) {
		x, err = p.store.Update(project, name, u.Tags, u.Notes)
		return err
	})
	return x, err
}

func (p *Portal) apiUpdateSample(r *http.Request, u sampleUpdate) (any, error) {
	return p.updateSample(r, r.PathValue("project"), r.PathValue("name"), u)
}

func (p *Portal) deleteSample(r *http.Request, project, name string) error {
	return p.sampleChange(r, project, "sample.delete", name, func(project string) error { return p.store.Delete(project, name) })
}

func (p *Portal) apiDeleteSample(w http.ResponseWriter, r *http.Request) {
	answer(w, http.StatusNoContent, nil, p.deleteSample(r, r.PathValue("project"), r.PathValue("name")))
}

func (p *Portal) verify(r *http.Request, project, name string) (bool, error) {
	project, err := p.storeProject(project)
	if err != nil {
		return false, err
	}
	ok, err := p.store.Verify(project, name)
	e := gateway.AuditEntry{Project: project, Action: "sample.verify", Target: name}
	if err == nil && !ok {
		e.Result, e.Detail = "mismatch", "the file no longer matches its sha256"
	}
	return ok, p.record(r, e, "failed", err)
}

func (p *Portal) apiVerify(w http.ResponseWriter, r *http.Request) {
	ok, err := p.verify(r, r.PathValue("project"), r.PathValue("name"))
	answer(w, http.StatusOK, map[string]bool{"matches": ok}, err)
}

// download sends a sample's content. A sample tagged no-download is refused (docs/design.md, section 17,
// question 14). Each download is in the audit.
func (p *Portal) download(w http.ResponseWriter, r *http.Request) {
	project, name := r.PathValue("project"), r.PathValue("name")
	project, err := p.storeProject(project)
	if err != nil {
		apiError(w, err)
		return
	}
	f, x, err := p.store.Open(project, name)
	if err != nil {
		apiError(w, err)
		return
	}
	defer func() { _ = f.Close() }()
	e := gateway.AuditEntry{Project: project, Action: "sample.download", Target: name}
	if slices.Contains(x.Tags, "no-download") {
		e.Result, e.Detail = "refused", "the sample is tagged no-download"
		p.audit(r, e)
		apiError(w, fmt.Errorf("%w: the sample is tagged no-download", errNoDownload))
		return
	}
	p.audit(r, e)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	http.ServeContent(w, r, "", x.Uploaded, f)
}

// samplesPage is the data of the Samples page: the projects with samples, the one it shows, the limits, and that
// project's samples, their use and the state of each one's analysis cache.
type samplesPage struct {
	Projects       []gateway.Project
	Project        string
	MaxFile, Quota int64
	Samples        []store.Sample
	Used           int64
	Caches         map[string]string
}

func (p *Portal) samplesPage(w http.ResponseWriter, r *http.Request) {
	projects, project := p.pickProject(r, func(kind string) bool { return p.stores[kind] })
	data := samplesPage{Projects: projects, Project: project, MaxFile: p.store.MaxFile, Quota: p.store.Quota}
	if project != "" {
		stored, err := p.storeProject(project)
		list, _ := p.samplesOf(stored)
		if err != nil {
			p.render(w, r, http.StatusNotFound, "notfound", "Not found", "samples", "That project does not exist.")
			return
		}
		used, _ := p.store.Used(stored)
		data.Samples, data.Used, data.Caches = list, used, p.cacheStates(stored, list)
	}
	p.render(w, r, http.StatusOK, "samples", "Samples", "samples", data)
}

// cacheStates gives the state of each sample's analysis cache by name, or nil when the project's kind has no cache.
func (p *Portal) cacheStates(project string, list []store.Sample) map[string]string {
	pr, err := p.cacheProject(project)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(list))
	for _, x := range list {
		if e, err := p.opt.Cache.Entry(pr, x.Name); err == nil {
			out[x.Name] = e.State
		}
	}
	return out
}

// uploadForm takes a multipart upload from the page without JavaScript. It streams the file part; the form token is
// in the address, because the body is not read before the check.
func (p *Portal) uploadForm(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	back := p.samplesLink(project)
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "the upload must be multipart/form-data", http.StatusBadRequest)
		return
	}
	part, err := nextFile(mr)
	if err != nil {
		p.redirect(w, r, back, "upload-empty")
		return
	}
	x, same, err := p.upload(r, project, part.FileName(), part)
	switch {
	case errors.Is(err, store.ErrTooLarge), errors.Is(err, store.ErrQuota):
		p.redirect(w, r, back, "upload-too-big")
	case errors.Is(err, store.ErrExists):
		p.redirect(w, r, back, "upload-exists")
	case errors.Is(err, store.ErrName):
		p.redirect(w, r, back, "upload-bad-name")
	case err != nil:
		p.redirect(w, r, back, "refused")
	case len(same) > 0:
		p.redirect(w, r, p.sampleLink(project, x), "duplicate")
	default:
		p.redirect(w, r, p.sampleLink(project, x), "uploaded")
	}
}

func (p *Portal) samplesLink(project string) string {
	return p.link("/samples?project=" + url.QueryEscape(project))
}

func (p *Portal) sampleLink(project string, x store.Sample) string {
	return p.link("/samples/" + x.SHA256 + "?project=" + url.QueryEscape(project) + "&name=" + url.QueryEscape(x.Name))
}

// sampleByHash finds a project's sample by its sha256, and by name when two have the same content. It also gives
// the project's samples.
func (p *Portal) sampleByHash(r *http.Request) (string, store.Sample, []store.Sample, error) {
	project, err := p.storeProject(r.URL.Query().Get("project"))
	if err != nil {
		return r.URL.Query().Get("project"), store.Sample{}, nil, err
	}
	list, err := p.samplesOf(project)
	if err != nil {
		return project, store.Sample{}, nil, err
	}
	name := r.URL.Query().Get("name")
	i := slices.IndexFunc(list, func(x store.Sample) bool {
		return x.SHA256 == r.PathValue("sha") && (name == "" || x.Name == name)
	})
	if i < 0 {
		return project, store.Sample{}, nil, store.ErrNotFound
	}
	return project, list[i], list, nil
}

func (p *Portal) samplePage(w http.ResponseWriter, r *http.Request) {
	project, x, list, err := p.sampleByHash(r)
	if err != nil {
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "samples", "That sample is not in this project.")
		return
	}
	var same []string
	for _, o := range list {
		if o.SHA256 == x.SHA256 && o.Name != x.Name {
			same = append(same, o.Name)
		}
	}
	p.render(w, r, http.StatusOK, "sample", x.Name, "samples", samplePage{
		Project: project, X: x, Same: same, NoDownload: slices.Contains(x.Tags, "no-download"),
		Cache:    p.cacheEntry(project, x.Name),
		Evidence: p.evidenceLink(project, x),
		Download: "/api/v1/projects/" + url.PathEscape(project) + "/samples/" + url.PathEscape(x.Name) + "/content",
	})
}

// samplePage is the data of a sample's page: the sample, the other names of its content, its analysis cache, and
// the links to its evidence and its content.
type samplePage struct {
	Project    string
	X          store.Sample
	Same       []string
	NoDownload bool
	Cache      *cachecap.Entry
	Evidence   string
	Download   string
}

func (p *Portal) sampleAction(w http.ResponseWriter, r *http.Request) {
	project, x, _, err := p.sampleByHash(r)
	if err != nil {
		p.redirect(w, r, p.samplesLink(project), "not-found")
		return
	}
	here := p.sampleLink(project, x)
	switch r.PathValue("action") {
	case "verify":
		ok, err := p.verify(r, project, x.Name)
		p.redirect(w, r, here, map[bool]string{true: "verified", false: "mismatch"}[ok && err == nil])
	case "edit":
		notes := strings.TrimSpace(r.PostFormValue("notes"))
		// An empty list, not nil, clears the tags.
		tags := orEmpty(strings.FieldsFunc(strings.ToLower(r.PostFormValue("tags")), func(c rune) bool { return c == ',' || c == ' ' }))
		if _, err := p.updateSample(r, project, x.Name, sampleUpdate{Tags: tags, Notes: &notes}); err != nil {
			p.redirect(w, r, here, "bad-tags")
			return
		}
		p.redirect(w, r, here, "saved")
	case "delete":
		if r.PostFormValue("confirm") != x.Name {
			p.redirect(w, r, here, "name-mismatch")
			return
		}
		if err := p.deleteSample(r, project, x.Name); err != nil {
			p.redirect(w, r, here, "refused")
			return
		}
		p.redirect(w, r, p.samplesLink(project), "deleted")
	case "analyse", "purge":
		method := map[string]string{"analyse": http.MethodPost, "purge": http.MethodDelete}[r.PathValue("action")]
		if _, err := p.cacheDo(r, method, project, x.Name); err != nil {
			p.redirect(w, r, here, "refused")
			return
		}
		p.redirect(w, r, here, "cache-"+r.PathValue("action"))
	default:
		p.notFound(w, r)
	}
}

func (p *Portal) sampleRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/projects/{project}/samples", p.apiSamples)
	m.HandleFunc("PUT /api/v1/projects/{project}/samples/{name}", p.apiUpload)
	m.HandleFunc("PATCH /api/v1/projects/{project}/samples/{name}", jsonAPI("sample", http.StatusOK, p.apiUpdateSample))
	m.HandleFunc("DELETE /api/v1/projects/{project}/samples/{name}", p.apiDeleteSample)
	m.HandleFunc("POST /api/v1/projects/{project}/samples/{name}/verify", p.apiVerify)
	m.HandleFunc("GET /api/v1/projects/{project}/samples/{name}/content", p.download)
	m.HandleFunc("GET "+h+"/samples", p.samplesPage)
	m.HandleFunc("POST "+h+"/samples", p.uploadForm)
	m.HandleFunc("GET "+h+"/samples/{sha}", p.samplePage)
	m.HandleFunc("POST "+h+"/samples/{sha}/{action}", p.sampleAction)
}
