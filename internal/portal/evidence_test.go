package portal

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

func TestEvidenceRecords(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("rea", "rec")
	e.addProject("plain", "code")

	// No cache yet: the page says so.
	contains(t, e.get("/local/evidence?project=rea", http.StatusOK), "has no main branch yet")

	merged := `{"id":"a/1","addr":"0x10","kind":"name","value":"init_clock","why":"writes RCC","session":"a","ts":"2026-01-01T00:00:00Z"}` + "\n"
	e.seedRepo("rea", map[string]string{
		"notes/merged.jsonl": merged, "notes/a.jsonl": merged, "src/secret.txt": "not evidence",
	}, nil)
	state := `{"conflicts":[{"dir":"notes/","conflicts":[{"addr":"0x20","kind":"name","records":[]}]}]}`
	if err := os.MkdirAll(filepath.Join(e.state, "projects", "rea"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.state, "projects", "rea", "records.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}

	body := e.get("/local/evidence?project=rea", http.StatusOK)
	contains(t, body, "init_clock", "writes RCC", "1 record conflicts in notes/", "notes/a.jsonl", "Download")
	if strings.Contains(body, "secret.txt") {
		t.Error("the page lists a file outside the evidence folders")
	}

	var view evidenceView
	if err := json.Unmarshal([]byte(e.get("/api/v1/projects/rea/evidence", http.StatusOK)), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Merged) != 1 || len(view.Files) != 2 || view.Conflicts != 1 || view.Records != "notes/" {
		t.Fatalf("view = %+v", view)
	}
	if got := e.get(view.Files[0].Download, http.StatusOK); got != merged {
		t.Errorf("download = %q", got)
	}
	e.get("/api/v1/projects/rea/evidence/file?path=src/secret.txt", http.StatusNotFound)
	e.get("/api/v1/projects/plain/evidence", http.StatusNotFound)
	e.get("/local/evidence?project=plain", http.StatusNotFound)
}

func TestEvidenceSamples(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("hw", "eda")
	upload(t, e, "hw", "fw.bin", "firmware")
	x, err := e.portal.store.Get("hw", "fw.bin")
	if err != nil {
		t.Fatal(err)
	}
	e.seedRepo("hw", map[string]string{"notes/" + x.SHA256[:8] + "/clock.md": "# Clock\n", "notes/other/x.md": "x"}, nil)

	contains(t, e.get("/local/samples/"+x.SHA256+"?project=hw", http.StatusOK), "/local/evidence?project=hw&amp;sample="+x.SHA256)
	contains(t, e.get("/local/evidence?project=hw", http.StatusOK), "Pick a sample.", "fw.bin")
	body := e.get("/local/evidence?project=hw&sample="+x.SHA256, http.StatusOK)
	contains(t, body, "clock.md")
	if strings.Contains(body, "other/x.md") || strings.Contains(body, "Merged records") {
		t.Error("the page shows another sample's notes, or records that the kind has not")
	}
	e.get("/api/v1/projects/hw/evidence?sample=00ff", http.StatusNotFound)
}

func TestEvidenceFolders(t *testing.T) {
	t.Parallel()
	smp := store.Sample{Name: "fw.bin", SHA256: "0123456789abcdef"}
	for _, c := range []struct {
		ek       evidenceKind
		smp      store.Sample
		rec, all string
		ok       bool
	}{
		{evidenceKind{records: "ev/{sha8}/"}, smp, "ev/01234567/", "ev/01234567/", true},
		{evidenceKind{records: "ev/{sample}/", notes: []string{"n/{name}.md"}}, smp, "ev/fw.bin/", "ev/fw.bin/ n/fw.bin.md", true},
		{evidenceKind{records: "ev/{sample}/"}, store.Sample{}, "", "", false},
		{evidenceKind{notes: []string{"docs/"}}, store.Sample{}, "", "docs/", true},
	} {
		rec, all, ok := c.ek.folders(c.smp)
		if rec != c.rec || strings.Join(all, " ") != c.all || ok != c.ok {
			t.Errorf("folders(%+v) = %q, %q, %v", c.ek, rec, all, ok)
		}
	}
}

// seedRecords makes a project rea of the records kind with three merged records of two kinds, and a session file.
func (e *env) seedRecords() {
	e.t.Helper()
	e.addProject("rea", "rec")
	merged := `{"id":"a/1","addr":"0x10","kind":"name","value":"init_clock","session":"a","ts":"2026-01-01T00:00:00Z"}` + "\n" +
		`{"id":"a/2","addr":"0x20","kind":"name","value":"uart_isr","session":"a","ts":"2026-01-01T00:00:00Z"}` + "\n" +
		`{"id":"a/3","addr":"0x30","kind":"type","value":"u32 (u8)","session":"a","ts":"2026-01-01T00:00:00Z"}` + "\n"
	e.seedRepo("rea", map[string]string{"notes/merged.jsonl": merged, "notes/a.jsonl": merged}, nil)
}

func TestTheEvidencePageOffersItsJSON(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.seedRecords()

	// Act
	body := e.get("/local/evidence?project=rea", http.StatusOK)

	// Assert
	contains(t, body, `href="/local/api/v1/projects/rea/evidence?name=&amp;sample=" download>Download JSON</a>`, "Files per session")
	contains(t, e.get("/api/v1/projects/rea/evidence?name=&sample=", http.StatusOK), `"value":"init_clock"`)
}

func TestTheEvidenceFilterKeepsMatchingRecordsAndFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, query   string
		shown, hidden []string
		count         string
	}{
		{name: "by value, in any case", query: "q=UART", shown: []string{"uart_isr"}, hidden: []string{"init_clock", "notes/a.jsonl"}, count: "1 of 3 shown"},
		{name: "by address", query: "q=0x30", shown: []string{"u32 (u8)"}, hidden: []string{"uart_isr"}, count: "1 of 3 shown"},
		{name: "by kind", query: "kind=name", shown: []string{"init_clock", "uart_isr", "notes/a.jsonl"}, hidden: []string{"u32 (u8)"}, count: "2 of 3 shown"},
		{name: "by path", query: "q=a.jsonl", shown: []string{"notes/a.jsonl"}, hidden: []string{"notes/merged.jsonl"}, count: "0 of 3 shown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := newEnv(t)
			e.seedRecords()

			// Act
			body := e.get("/local/evidence?project=rea&"+tc.query, http.StatusOK)

			// Assert
			contains(t, body, tc.count)
			contains(t, body, tc.shown...)
			for _, h := range tc.hidden {
				if strings.Contains(body, ">"+h+"<") {
					t.Errorf("the filter keeps %q", h)
				}
			}
		})
	}
}

func TestTheEvidenceKindSelectListsTheKindsOfTheRecords(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.seedRecords()

	// Act
	body := e.get("/local/evidence?project=rea&kind=type", http.StatusOK)

	// Assert
	contains(t, body, `<option value="">all</option><option value="name">name</option><option value="type" selected>type</option>`)
}

func TestACacheWithoutItsBaseBranchHasNoEvidenceYet(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.srv.AddProject(t.Context(), gateway.Project{Name: "rea", Kind: "rec", BaseBranch: "dev"}); err != nil {
		t.Fatal(err)
	}
	e.seedRepo("rea", map[string]string{"notes/a.jsonl": "{}\n"}, nil)

	body := e.get("/api/v1/projects/rea/evidence", http.StatusOK)

	var view evidenceView
	if err := json.Unmarshal([]byte(body), &view); err != nil || view.Commit != "" || len(view.Files) != 0 {
		t.Errorf("view = %s, want no commit and no files", body)
	}
}
