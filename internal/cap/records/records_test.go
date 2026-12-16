package records

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/reduce/records"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	workspace.SyncWait = 10 * time.Millisecond
	os.Exit(m.Run())
}

type env struct {
	cap *Capability
	srv *gateway.Server
	mcp *mcptest.Client
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := (gitx.Git{}).Run(t.Context(), dir, args...); err != nil {
		t.Fatal(err)
	}
}

// remote makes the project's "GitHub": a plan with two regions of a sample.
func remote(t *testing.T, dir string) string {
	t.Helper()
	bare, seed := filepath.Join(dir, "remote.git"), filepath.Join(dir, "seed")
	git(t, dir, "init", "--quiet", "--bare", bare)
	git(t, dir, "init", "--quiet", seed)
	if err := os.MkdirAll(filepath.Join(seed, ".sessions"), 0o750); err != nil {
		t.Fatal(err)
	}
	plan := `{"units":[{"id":"region:a","ranges":["0x1000-0x2000"]},{"id":"region:b","ranges":["0x2000-0x3000"]}]}`
	if err := os.WriteFile(filepath.Join(seed, ".sessions", "units.json"), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "-m", "first")
	git(t, seed, "push", "--quiet", bare, "HEAD:refs/heads/main")
	return bare
}

const kindConfig = `"units":{"claims":[{"tool":"echo","arg":"address","kind":"range"}]},
	"records":{"tools":[
		{"tool":"echo","record":"name","addr":"address","value":"name","why":"why"},
		{"tool":"whoami","record":"name","addr":"address","value":"name"},
		{"tool":"nothing","record":"name","addr":"address","value":"name"}]}`

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + filepath.Join(dir, "state") + `",
		"kinds":{"rea":{"capabilities":["workspace","units","records"],"workspace":"git","projects":true,` + kindConfig + `,
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var capability *Capability
	srv, err := gateway.New(cfg, gateway.Options{Capabilities: map[string]gateway.Factory{
		workspace.Name: workspace.New, unitscap.Name: unitscap.New,
		Name: func(env gateway.CapabilityEnv) (gateway.Capability, error) {
			c, err := New(env)
			capability, _ = c.(*Capability)
			return c, err
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddProject(gateway.Project{Name: "app", Kind: "rea", Repo: remote(t, dir), BaseBranch: "main"}); err != nil {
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
	return &env{cap: capability, srv: srv, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: ts.Client()}}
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
	checkLead(t, e, []string{filepath.Join(adir, "notes", a+".jsonl"), filepath.Join(bdir, "notes", b+".jsonl")}, b)
}

// checkLead has the lead merge the branches, then the records. b is the session whose record the lead picks.
func checkLead(t *testing.T, e *env, files []string, b string) {
	t.Helper()
	lead, ldir := e.open()
	if err := e.cap.units.SetLead("app", lead, "agent/lead"); err != nil {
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
	refused(t, e, lead, "no record has the id")
	out = e.mcp.OK("app", lead, "reduce_records", `{"pick":"`+b+`/2"}`)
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
		if err := e.cap.Policy(e.srv.Projects()[0], branch, &pol); err != nil {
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
	if got := summary("notes/", 1, nil, cs); !strings.Contains(got, "2 more conflicts") {
		t.Errorf("summary = %s", got)
	}
}
