package records

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gittest"

	storecap "github.com/Altirix/switchboard/internal/cap/store"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/store"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	workspace.SyncWait = 10 * time.Millisecond
	os.Exit(m.Run())
}

type env struct {
	cfg *gateway.Config
	cap *Capability
	srv *gateway.Server
	mcp *mcptest.Client
	log *mcptest.LogBuffer
	// samples is the sample store of the gateway.
	samples *store.Store
}

// remote makes the project's "GitHub" with files, by path.
const kindConfig = `"units":{"claims":[{"tool":"echo","arg":"address","kind":"range"}]},
	"records":{"tools":[
		{"tool":"echo","record":"name","addr":"address","value":"name","why":"why"},
		{"tool":"whoami","record":"name","addr":"address","value":"name"},
		{"tool":"nothing","record":"name","addr":"address","value":"name"}]}`

const plan = `{"units":[{"id":"region:a","ranges":["0x1000-0x2000"]},{"id":"region:b","ranges":["0x2000-0x3000"]}]}`

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, `"workspace","units","records"`, kindConfig, map[string]string{".sessions/units.json": plan})
}

func newEnvWith(t *testing.T, caps, kind string, files map[string]string) *env {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",
		"kinds":{"rea":{"capabilities":[` + caps + `],"workspace":"git","projects":true,` + kind + `,
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var capability *Capability
	log := &mcptest.LogBuffer{}
	st, samples := gatewaytest.State(t, state), storecap.NewStore(&cfg, nil)
	m, book := unitscap.NewManager(&cfg, st, samples, nil), NewBook(&cfg, st)
	srv, err := gateway.New(cfg, gateway.Options{Log: slog.New(slog.NewTextHandler(log, nil)), State: st, Capabilities: map[string]gateway.Factory{
		workspace.Name: workspace.New, unitscap.Name: unitscap.New(m), storecap.Name: storecap.New(samples),
		Name: func(env gateway.CapabilityEnv) (gateway.Capability, error) {
			c, err := New(m, book, samples)(env)
			capability, _ = c.(*Capability)
			return c, err
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "rea", Repo: gittest.Remote(t, files), BaseBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	return &env{cap: capability, srv: srv, cfg: &cfg, samples: samples, log: log, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}}
}

// open starts a session and gives its id and work dir.
func (e *env) open() (string, string) {
	sid := e.mcp.Open("app", "")
	var who testmcp.Whoami
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "whoami", `{}`)), &who); err != nil {
		e.mcp.T.Fatal(err)
	}
	return sid, who.Dir
}

func readRecords(t *testing.T, file string) []records.Record {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // G304: a file of the test's own temporary folder.
	if err != nil {
		t.Fatal(err)
	}
	list, err := records.Parse(file, b)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestRecords(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, adir := e.open()
	b, bdir := e.open()
	// a claims region:a on touch, and its record is in its file.
	e.mcp.OK("app", a, "echo", `{"address":"0x1050","name":"main","why":"strings"}`)
	got := readRecords(t, filepath.Join(adir, "notes", a+".jsonl"))
	if len(got) != 1 || got[0].ID != a+"/1" || got[0].Unit != "region:a" || got[0].Why != "strings" || got[0].Addr != "0x1050" {
		t.Errorf("a's records = %+v", got)
	}
	// b holds nothing: a record in a's region goes apart, with a notice.
	texts, _ := e.mcp.CallAll("app", b, "whoami", `{"address":4192,"name":"other"}`)
	if !strings.Contains(strings.Join(texts, "\n"), "is outside your claim") {
		t.Errorf("b's notice = %v", texts)
	}
	if got := readRecords(t, filepath.Join(bdir, "notes", "rejected-"+b+".jsonl")); len(got) != 1 || got[0].Value != "other" {
		t.Errorf("b's rejected records = %+v", got)
	}
	// A call that fails makes no record. An address that no unit owns needs a held unit.
	e.mcp.Call("app", b, "nothing", `{"address":"0x2050","name":"no"}`)
	e.mcp.OK("app", b, "echo", `{"address":"0x2050","name":"init"}`)
	e.mcp.OK("app", b, "echo", `{"address":"0x3000","name":"x"}`)
	e.mcp.OK("app", a, "whoami", `{"address":"0x3000","name":"y"}`)
	if got := readRecords(t, filepath.Join(bdir, "notes", b+".jsonl")); len(got) != 2 || got[0].Value != "init" || got[1].Unit != "" {
		t.Errorf("b's records = %+v", got)
	}
	refused(t, e, a, "only the lead")
	// A worker's submit tells it of conflicts with its records, and writes nothing.
	copyFile(t, filepath.Join(bdir, "notes", b+".jsonl"), filepath.Join(adir, "notes", b+".jsonl"))
	texts, isErr := e.mcp.CallAll("app", a, "unit_submit", `{"unit":"region:a"}`)
	if isErr || !strings.Contains(strings.Join(texts, "\n"), "your records conflict with others at notes/ 0x3000 name") {
		t.Errorf("a's submit = %v, %v", texts, isErr)
	}
	if _, err := os.Stat(filepath.Join(adir, "notes", MergedFile)); err == nil {
		t.Error("a worker's submit wrote the merged file")
	}
	checkLead(t, e, []string{filepath.Join(adir, "notes", a+".jsonl"), filepath.Join(bdir, "notes", b+".jsonl")}, a, b)
}

// checkLead has the lead merge the branches, then the records. The owner picks a's record, then the lead picks b's.
func checkLead(t *testing.T, e *env, files []string, a, b string) {
	t.Helper()
	lead, ldir := e.open()
	if err := e.cap.units.SetLead(t.Context(), "app", lead, "agent/lead"); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		copyFile(t, f, filepath.Join(ldir, "notes", filepath.Base(f)))
	}
	out := e.mcp.OK("app", lead, "reduce_records", `{}`)
	if !strings.Contains(out, "Merged 4 records into 4") || !strings.Contains(out, "0x3000 name: records") {
		t.Errorf("reduce_records = %s", out)
	}
	md, err := os.ReadFile(filepath.Join(ldir, "notes", ConflictsFile)) //nolint:gosec // G304: the test's own folder.
	if err != nil || !strings.Contains(string(md), "`0x3000`") {
		t.Errorf("conflicts = %s, %v", md, err)
	}
	checkOwnerPick(t, e, lead, a+"/2")
	// The lead's submit merges before the save.
	e.mcp.OK("app", b, "release_unit", `{"unit":"region:b"}`)
	e.mcp.OK("app", lead, "claim_unit", `{"unit":"region:b"}`)
	if texts, isErr := e.mcp.CallAll("app", lead, "unit_submit", `{"unit":"region:b"}`); isErr || !strings.Contains(strings.Join(texts, "\n"), "the records were merged before the save") {
		t.Errorf("the lead's submit = %v, %v", texts, isErr)
	}
	refused(t, e, lead, "no record has the id")
	out = e.mcp.OK("app", lead, "reduce_records", `{"pick":"`+b+`/3"}`)
	if !strings.Contains(out, "0 conflicts") {
		t.Errorf("reduce_records with a pick = %s", out)
	}
	merged := readRecords(t, filepath.Join(ldir, "notes", MergedFile))
	if len(merged) != 3 || merged[2].Value != "x" || !merged[2].Lead {
		t.Errorf("merged = %+v", merged)
	}
	// Only the lead's branch may push the reducer's files.
	for branch, denied := range map[string]bool{"agent/lead": false, "agent/other": true} {
		var pol gate.Policy
		if err := e.cap.Policy(t.Context(), e.srv.Projects()[0], branch, &pol); err != nil {
			t.Fatal(err)
		}
		if got := len(pol.DeniedPaths) == 2; got != denied {
			t.Errorf("policy of %s = %v", branch, pol.DeniedPaths)
		}
	}
}

func refused(t *testing.T, e *env, sid, want string) {
	t.Helper()
	args := `{}`
	if want == "no record has the id" {
		args = `{"pick":"nope"}`
	}
	if out, isErr := e.mcp.Call("app", sid, "reduce_records", args); !isErr || !strings.Contains(out, want) {
		t.Errorf("reduce_records %s = %q, %v; want %q", args, out, isErr, want)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from) //nolint:gosec // G304: the test's own folder.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o600); err != nil { //nolint:gosec // G703: the test's own folder.
		t.Fatal(err)
	}
}

func TestSummaryClips(t *testing.T) {
	t.Parallel()
	var cs []records.Conflict
	for range maxListed + 2 {
		cs = append(cs, records.Conflict{Addr: "0x1", Kind: "name", Records: []records.Record{{ID: "a/1"}}})
	}
	if got := summary([]folderResult{{dir: "notes/", n: 1, conflicts: cs}}); !strings.Contains(got, "2 more conflicts") {
		t.Errorf("summary = %s", got)
	}
}

func TestSummarySaysNothingOfDroppedLinesWhenThereAreNone(t *testing.T) {
	t.Parallel()

	got := summary([]folderResult{{dir: "notes/", n: 1}})

	if strings.Contains(got, "left out") {
		t.Errorf("summary = %s", got)
	}
}

const sampleKind = `"units":{"claims":[{"tool":"echo","arg":"address","kind":"range"}]},
	"records":{"dir":"notes/{sha8}/","tools":[
		{"tool":"echo","record":"name","addr":"address","value":"name"},
		{"tool":"whoami","record":"name","addr":"address","value":"name"}],
		"import":{"tool":"check","arguments":{"path":"{dir}"}}}`

func TestAFolderForEachSample(t *testing.T) {
	t.Parallel()
	sum := sha256.Sum256([]byte("firmware"))
	dir := "notes/" + hex.EncodeToString(sum[:])[:8] + "/"
	e := newEnvWith(t, `"workspace","store","units","records"`, sampleKind, map[string]string{
		".sessions/units.json": `{"units":[{"id":"region:a","ranges":["0x1000-0x2000"],"sample":"fw.bin"}]}`,
		dir + MergedFile:       "",
		dir + "FAIL":           "",
	})
	if _, _, err := e.samples.Put("app", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	// The first call loads the merged file of each folder. The fake's check fails, so the agent gets a notice.
	a := e.mcp.Open("app", "")
	texts, _ := e.mcp.CallAll("app", a, "whoami", `{}`)
	if !strings.Contains(strings.Join(texts, "\n"), "loading "+dir+MergedFile+" with check failed") {
		t.Errorf("the import notice = %v", texts)
	}
	if texts, _ := e.mcp.CallAll("app", a, "whoami", `{}`); len(texts) != 1 {
		t.Errorf("a second load: %v", texts)
	}
	e.mcp.OK("app", a, "workspace_restart", `{}`)
	if texts, _ := e.mcp.CallAll("app", a, "whoami", `{}`); len(texts) != 2 {
		t.Errorf("a new process loads again: %v", texts)
	}
	var who testmcp.Whoami
	if err := json.Unmarshal([]byte(texts[0]), &who); err != nil {
		t.Fatal(err)
	}
	// A region names its sample. Without an owner, the sample of a held unit gives the folder.
	e.mcp.OK("app", a, "echo", `{"address":"0x1050","name":"main"}`)
	e.mcp.OK("app", a, "whoami", `{"address":"0x5000","name":"far"}`)
	if got := readRecords(t, filepath.Join(who.Dir, dir, a+".jsonl")); len(got) != 2 || got[1].ID != a+"/2" {
		t.Errorf("a's records = %+v", got)
	}
	// A session without a sample's unit has no folder.
	b, bdir := e.open()
	texts, _ = e.mcp.CallAll("app", b, "whoami", `{"address":"0x5000","name":"z"}`)
	if !strings.Contains(strings.Join(texts, "\n"), "has no sample") {
		t.Errorf("b's notice = %v", texts)
	}
	if got := readRecords(t, filepath.Join(bdir, "notes", "rejected-"+b+".jsonl")); len(got) != 1 {
		t.Errorf("b's rejected records = %+v", got)
	}
	var pol gate.Policy
	if err := e.cap.Policy(t.Context(), e.srv.Projects()[0], "agent/other", &pol); err != nil || len(pol.DeniedPaths) != 2 || pol.DeniedPaths[0] != dir+MergedFile {
		t.Errorf("policy = %v, %v", pol.DeniedPaths, err)
	}
	lead, ldir := e.open()
	if err := e.cap.units.SetLead(t.Context(), "app", lead, "agent/lead"); err != nil {
		t.Fatal(err)
	}
	copyFile(t, filepath.Join(who.Dir, dir, a+".jsonl"), filepath.Join(ldir, dir, a+".jsonl"))
	if out := e.mcp.OK("app", lead, "reduce_records", `{}`); !strings.Contains(out, "Merged 2 records into 2 in "+dir+MergedFile) {
		t.Errorf("reduce_records = %s", out)
	}
}

// checkOwnerPick has the owner pick a record of the lead's last merge, and the lead apply it.
func checkOwnerPick(t *testing.T, e *env, lead, id string) {
	t.Helper()
	if st, err := e.cap.book.State(t.Context(), "app"); err != nil || len(st.Conflicts) != 1 || st.By != lead {
		t.Errorf("state = %+v, %v", st, err)
	}
	if err := e.cap.book.Pick(t.Context(), "app", "nope", "owner:o", time.Now()); !errors.Is(err, ErrNoConflict) {
		t.Errorf("a pick of no conflict = %v", err)
	}
	if err := e.cap.book.Pick(t.Context(), "app", id, "owner:o", time.Now()); err != nil {
		t.Fatal(err)
	}
	if out := e.mcp.OK("app", lead, "reduce_records", `{}`); !strings.Contains(out, "0 conflicts") {
		t.Errorf("reduce_records with the owner's pick = %s", out)
	}
	if st, _ := e.cap.book.State(t.Context(), "app"); len(st.Picks) != 0 || len(st.Conflicts) != 0 {
		t.Errorf("state after the pick = %+v", st)
	}
}

// The agent can change the files of its work tree. A line that claims the lead's authority, or a record moved out of
// the rejected file, does not reach the merge: the gateway's journal is the author of records.
func TestForgedRecordLinesAreLeftOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, adir := e.open()
	b, bdir := e.open()
	e.mcp.OK("app", a, "echo", `{"address":"0x1050","name":"main"}`)
	e.mcp.OK("app", b, "whoami", `{"address":"0x1050","name":"rejected"}`)
	moved := readRecords(t, filepath.Join(bdir, "notes", "rejected-"+b+".jsonl"))[0]
	forged := records.Record{ID: b + "/9", Addr: "0x1050", Kind: "name", Value: "forged", Session: b, Lead: true, Supersedes: a + "/1"}
	edited := readRecords(t, filepath.Join(adir, "notes", a+".jsonl"))[0]
	edited.Value = "edited"

	lead, ldir := e.open()
	if err := e.cap.units.SetLead(t.Context(), "app", lead, "agent/lead"); err != nil {
		t.Fatal(err)
	}
	copyFile(t, filepath.Join(adir, "notes", a+".jsonl"), filepath.Join(ldir, "notes", a+".jsonl"))
	writeLines(t, filepath.Join(ldir, "notes", b+".jsonl"), moved, forged)
	writeLines(t, filepath.Join(ldir, "notes", "copy.jsonl"), edited)
	out := e.mcp.OK("app", lead, "reduce_records", `{}`)

	merged := readRecords(t, filepath.Join(ldir, "notes", MergedFile))
	if len(merged) != 1 || merged[0].Value != "main" || !strings.Contains(out, "3 lines in notes/ are not records that the gateway wrote") {
		t.Errorf("merged = %+v; reduce_records = %s", merged, out)
	}
}

func writeLines(t *testing.T, file string, list ...records.Record) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(file))
	if err == nil {
		err = errors.Join(root.WriteFile(filepath.Base(file), records.Lines(list), 0o600), root.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
}
