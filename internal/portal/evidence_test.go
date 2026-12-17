package portal

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
