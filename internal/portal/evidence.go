package portal

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/store"
)

const (
	// maxEvidenceFiles is the most files that the evidence page lists.
	maxEvidenceFiles = 2000
	// maxMerged is the largest merged.jsonl that the evidence page reads. A larger one is only a download.
	maxMerged = 8 << 20
)

// evidenceKind is where a kind keeps the evidence of a sample in git (docs/portal.md, section 6j).
type evidenceKind struct {
	// records is the records folder, which may end in {sample}/ or {sha8}/.
	records string
	// notes are the paths of the kind's sample units, which may hold {name} and {sha8}.
	notes []string
}

// evidenceFile is a file of a sample's evidence in the base branch.
type evidenceFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Download is the portal address of the file.
	Download string `json:"download"`
}

// evidenceView is the evidence of a sample, read from the base branch of the project's cache.
type evidenceView struct {
	Branch string `json:"branch"`
	Commit string `json:"commit,omitempty"`
	// NeedSample is true when the folders hold the sample, and the request names none.
	NeedSample bool `json:"needSample,omitempty"`
	// Records is the records folder, and Merged the lead's last merge in it.
	Records   string           `json:"records,omitempty"`
	Merged    []records.Record `json:"merged"`
	Conflicts int              `json:"conflicts"`
	// TooBig is true when merged.jsonl is too large to show. It is still a download.
	TooBig bool           `json:"tooBig,omitempty"`
	Files  []evidenceFile `json:"files"`
}

// evidenceKinds gives the evidence layout of each kind with a git workspace and records or sample units.
func evidenceKinds(cfg gateway.Config) map[string]evidenceKind {
	out := map[string]evidenceKind{}
	for name, k := range cfg.Kinds {
		var ek evidenceKind
		if k.Records != nil {
			ek.records = k.Records.Dir
		}
		if k.Units != nil && k.Units.Samples != nil {
			ek.notes = k.Units.Samples.Paths
		}
		if k.Workspace == "git" && (ek.records != "" || len(ek.notes) > 0) {
			out[name] = ek
		}
	}
	return out
}

// evidenceProject gives a project whose kind has evidence, by its stored name.
func (p *Portal) evidenceProject(name string) (gateway.Project, evidenceKind, error) {
	pr, err := p.project(name)
	ek, ok := p.evidence[pr.Kind]
	if err == nil && !ok {
		err = errNoProject
	}
	return pr, ek, err
}

// evidenceSample finds a sample by its sha256, and by name when two have the same content. No sha256 gives the zero
// sample, which is no sample.
func (p *Portal) evidenceSample(project, sha, name string) (store.Sample, error) {
	if sha == "" || !p.stores[p.kindOf(project)] {
		return store.Sample{}, nil
	}
	list, err := p.samplesOf(project)
	if err != nil {
		return store.Sample{}, err
	}
	i := slices.IndexFunc(list, func(x store.Sample) bool { return x.SHA256 == sha && (name == "" || x.Name == name) })
	if i < 0 {
		return store.Sample{}, store.ErrNotFound
	}
	return list[i], nil
}

// evidenceLink gives the evidence page of a sample, or "" when its project keeps no evidence.
func (p *Portal) evidenceLink(project string, x store.Sample) string {
	if _, ok := p.evidence[p.kindOf(project)]; !ok {
		return ""
	}
	return p.link("/evidence?project=" + url.QueryEscape(project) + "&sample=" + x.SHA256 + "&name=" + url.QueryEscape(x.Name))
}

func (p *Portal) kindOf(project string) string {
	pr, _ := p.project(project)
	return pr.Kind
}

// folders gives the records folder and every evidence folder of a sample. ok is false when a folder needs a sample
// and there is none.
func (ek evidenceKind) folders(smp store.Sample) (rec string, all []string, ok bool) {
	none := smp.SHA256 == ""
	name, sha8 := smp.Name, smp.SHA256[:min(8, len(smp.SHA256))]
	if ek.records != "" {
		base, templated := gateway.RecordsBase(ek.records)
		switch {
		case !templated:
			rec = ek.records
		case none:
			return "", nil, false
		case strings.HasSuffix(ek.records, gateway.SHA8Template+"/"):
			rec = base + sha8 + "/"
		default:
			rec = base + name + "/"
		}
		all = append(all, rec)
	}
	for _, n := range ek.notes {
		if none && strings.ContainsAny(n, "{") {
			return "", nil, false
		}
		all = append(all, strings.NewReplacer("{name}", name, "{sha8}", sha8).Replace(n))
	}
	return rec, all, true
}

// evidenceOf reads the evidence of a sample from the base branch of the project's cache. A project whose cache is
// not there yet has none.
func (p *Portal) evidenceOf(ctx context.Context, name, sha, sampleName string) (evidenceView, error) {
	pr, ek, err := p.evidenceProject(name)
	if err != nil {
		return evidenceView{}, err
	}
	smp, err := p.evidenceSample(pr.Name, sha, sampleName)
	if err != nil {
		return evidenceView{}, err
	}
	view := evidenceView{Branch: pr.BaseBranch, Merged: []records.Record{}, Files: []evidenceFile{}}
	rec, folders, ok := ek.folders(smp)
	if !ok {
		view.NeedSample = true
		return view, nil
	}
	view.Records = rec
	ctx, cancel := context.WithTimeout(ctx, branchTimeout)
	defer cancel()
	cache := workspace.CacheDir(gateway.ProjectDir(p.stateDir, pr.Name))
	if view.Commit, err = p.git.RevParse(ctx, cache, "refs/heads/"+pr.BaseBranch); err != nil || view.Commit == "" {
		return view, nil // A project without a cache, or without its base branch, has no evidence yet.
	}
	if view.Files, err = p.evidenceFiles(ctx, cache, view.Commit, folders); err != nil {
		return view, err
	}
	q := url.Values{"sample": {sha}, "name": {sampleName}}
	for i := range view.Files {
		q.Set("path", view.Files[i].Path)
		view.Files[i].Download = "/api/v1/projects/" + url.PathEscape(pr.Name) + "/evidence/file?" + q.Encode()
	}
	if rec != "" {
		err = p.readMerged(ctx, cache, &view)
		view.Conflicts = p.conflictCount(ctx, pr.Name, rec)
	}
	return view, err
}

// evidenceFiles lists the files in the folders at a commit.
func (p *Portal) evidenceFiles(ctx context.Context, cache, commit string, folders []string) ([]evidenceFile, error) {
	args := append([]string{"--literal-pathspecs", "ls-tree", "-r", "-l", "-z", "--full-tree", commit, "--"}, folders...)
	out, err := p.git.Run(ctx, cache, args...)
	if err != nil {
		return nil, err
	}
	files := []evidenceFile{}
	for entry := range strings.SplitSeq(out, "\x00") {
		meta, file, ok := strings.Cut(entry, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 || f[1] != "blob" {
			continue
		}
		size, _ := strconv.ParseInt(f[3], 10, 64)
		files = append(files, evidenceFile{Path: file, Size: size})
	}
	return files[:min(len(files), maxEvidenceFiles)], nil
}

// readMerged reads the lead's merged records, when merged.jsonl is there and small enough to show.
func (p *Portal) readMerged(ctx context.Context, cache string, view *evidenceView) error {
	i := slices.IndexFunc(view.Files, func(f evidenceFile) bool { return f.Path == view.Records+recordscap.MergedFile })
	if i < 0 {
		return nil
	}
	if view.TooBig = view.Files[i].Size > maxMerged; view.TooBig {
		return nil
	}
	b, err := p.git.Run(ctx, cache, "cat-file", "blob", view.Commit+":"+view.Files[i].Path)
	if err != nil {
		return err
	}
	list, err := records.Parse(recordscap.MergedFile, []byte(b))
	view.Merged = append(view.Merged, list...)
	return err
}

// conflictCount counts the conflicts of the lead's last merge in a records folder.
func (p *Portal) conflictCount(ctx context.Context, project, dir string) int {
	list, _ := p.conflictsOf(ctx, project)
	n := 0
	for _, fc := range list {
		if fc.Dir == dir {
			n += len(fc.Conflicts)
		}
	}
	return n
}

// evidenceQuery is the sample part of an evidence address.
func evidenceQuery(r *http.Request) (sha, name string) {
	return r.URL.Query().Get("sample"), r.URL.Query().Get("name")
}

func (p *Portal) apiEvidence(w http.ResponseWriter, r *http.Request) {
	sha, name := evidenceQuery(r)
	view, err := p.evidenceOf(r.Context(), r.PathValue("project"), sha, name)
	answer(w, http.StatusOK, view, err)
}

// evidenceDownload sends one file of a sample's evidence. It must be in the listing, so no other file of the
// repository leaves this way.
func (p *Portal) evidenceDownload(w http.ResponseWriter, r *http.Request) {
	sha, name := evidenceQuery(r)
	view, err := p.evidenceOf(r.Context(), r.PathValue("project"), sha, name)
	file := r.URL.Query().Get("path")
	if err == nil && !slices.ContainsFunc(view.Files, func(f evidenceFile) bool { return f.Path == file }) {
		err = store.ErrNotFound
	}
	if err != nil {
		apiError(w, err)
		return
	}
	pr, _, _ := p.evidenceProject(r.PathValue("project"))
	b, err := p.git.Run(r.Context(), workspace.CacheDir(gateway.ProjectDir(p.stateDir, pr.Name)), "cat-file", "blob", view.Commit+":"+file)
	if err != nil {
		apiError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.NewReplacer(`"`, "", `\`, "").Replace(path.Base(file))+`"`)
	_, _ = w.Write([]byte(b)) //nolint:gosec // G705: an attachment of type octet-stream, with nosniff, is not rendered.
}

// evidencePage is the data of the Evidence page: the projects with evidence, the one it shows, the sample it
// filters by, its records before and after the text and kind filter, and the project's samples.
type evidencePage struct {
	Projects  []gateway.Project
	Project   string
	SHA, Name string
	Total     int
	Kinds     []string
	View      *evidenceView
	Q, Kind   string
	JSON      string
	Samples   []store.Sample
}

func (p *Portal) evidencePage(w http.ResponseWriter, r *http.Request) {
	projects, project := p.pickProject(r, func(kind string) bool { _, ok := p.evidence[kind]; return ok })
	sha, name := evidenceQuery(r)
	data := evidencePage{Projects: projects, Project: project, SHA: sha, Name: name}
	if project != "" {
		view, err := p.evidenceOf(r.Context(), project, sha, name)
		if err != nil {
			p.render(w, r, statusOf(err), "notfound", "Not found", "evidence", "That project or sample does not exist, or the project keeps no evidence.")
			return
		}
		q, kind := r.URL.Query().Get("q"), r.URL.Query().Get("kind")
		data.Total, data.Kinds = len(view.Merged), recordKinds(view.Merged)
		filterEvidence(&view, q, kind)
		data.View, data.Q, data.Kind = &view, q, kind
		data.JSON = "/api/v1/projects/" + url.PathEscape(project) + "/evidence?" + url.Values{"sample": {sha}, "name": {name}}.Encode()
		if p.stores[p.kindOf(project)] {
			data.Samples, _ = p.samplesOf(project)
		}
	}
	p.render(w, r, http.StatusOK, "evidence", "Evidence", "evidence", data)
}

// recordKinds gives the kinds of the records, in order, once each.
func recordKinds(list []records.Record) []string {
	var kinds []string
	for _, r := range list {
		if !slices.Contains(kinds, r.Kind) {
			kinds = append(kinds, r.Kind)
		}
	}
	slices.Sort(kinds)
	return kinds
}

// filterEvidence keeps the merged records of a kind, or of every kind when kind is "", whose address or value holds
// q, and the files whose path holds q. Case does not matter.
func filterEvidence(view *evidenceView, q, kind string) {
	q = strings.ToLower(strings.TrimSpace(q))
	has := func(s string) bool { return strings.Contains(strings.ToLower(s), q) }
	view.Merged = slices.DeleteFunc(view.Merged, func(r records.Record) bool {
		return (kind != "" && r.Kind != kind) || (!has(r.Addr) && !has(r.Value))
	})
	view.Files = slices.DeleteFunc(view.Files, func(f evidenceFile) bool { return !has(f.Path) })
}

func (p *Portal) evidenceRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/projects/{project}/evidence", p.apiEvidence)
	m.HandleFunc("GET /api/v1/projects/{project}/evidence/file", p.evidenceDownload)
	m.HandleFunc("GET "+h+"/evidence", p.evidencePage)
}
