package shared

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/state"
	samplestore "github.com/Altirix/switchboard/internal/store"

	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/testmcp"
	"github.com/Altirix/switchboard/internal/units"
)

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	workspace.SyncWait = 10 * time.Millisecond
	os.Exit(m.Run())
}

type env struct {
	state string
	cap   *Capability
	mcp   *mcptest.Client
}

// remote makes the project's "GitHub": two boards and two interfaces on main.
const kindConfig = `"units":{"discover":[
		{"match":"boards/*/*.kicad_pcb","id":"board:{stem}","paths":["{dir}/"]},
		{"match":"interfaces/*.yaml","id":"iface:{stem}","paths":["{dir}/{name}"]}],
		"claims":[{"tool":"write","arg":"path","kind":"path"}]},
	"shared":{"units":["iface:*"],"requires":[{"unit":"board:*","needs":["iface:*"]}]}`

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, `"workspace","units","shared"`, kindConfig)
}

func newEnvWith(t *testing.T, caps, kind string) *env {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",
		"kinds":{"eda":{"capabilities":[` + caps + `],"workspace":"git","projects":true,` + kind + `,
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var capability *Capability
	st, samples := gatewaytest.State(t, state), samplestore.New(state)
	m := unitscap.NewManager(&cfg, st, samples, nil)
	records := recordscap.NewBook(&cfg, st)
	srv, err := gateway.New(cfg, gateway.Options{State: st, Capabilities: map[string]gateway.Factory{
		workspace.Name: workspace.New, unitscap.Name: unitscap.New(m), recordscap.Name: recordscap.New(m, records, samples),
		Name: func(env gateway.CapabilityEnv) (gateway.Capability, error) {
			c, err := New(NewBook(&cfg, st, m), records)(env)
			capability, _ = c.(*Capability)
			return c, err
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "eda", Repo: gittest.Remote(t, gittest.Files("boards/main/main.kicad_pcb", "boards/io/io.kicad_pcb", "interfaces/a.yaml", "interfaces/b.yaml"))}); err != nil {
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
	return &env{state: state, cap: capability, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}}
}

func (e *env) open() string {
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	return sid
}

func (e *env) refused(sid, tool, args, want string) {
	e.mcp.T.Helper()
	out, isErr := e.mcp.Call("app", sid, tool, args)
	if !isErr || !strings.Contains(out, want) {
		e.mcp.T.Errorf("%s %s = %q, %v; want an error with %q", tool, args, out, isErr, want)
	}
}

// notices gives the notices that ride on the next call of a session.
func (e *env) notices(sid string) []string {
	e.mcp.T.Helper()
	texts, isErr := e.mcp.CallAll("app", sid, "whoami", `{}`)
	if isErr {
		e.mcp.T.Fatalf("whoami: %v", texts)
	}
	return texts[1:]
}

func (e *env) workdir(sid string) string {
	e.mcp.T.Helper()
	var who testmcp.Whoami
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "whoami", `{}`)), &who); err != nil {
		e.mcp.T.Fatal(err)
	}
	return who.Dir
}

func hasNotice(notes []string, want string) bool {
	return slices.ContainsFunc(notes, func(n string) bool { return strings.HasPrefix(n, "Switchboard notice: ") && strings.Contains(n, want) })
}

func TestChangeRequestsAndStaleUnits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner, worker, late := e.open(), e.open(), e.open()
	e.mcp.OK("app", owner, "write", `{"path":"interfaces/a.yaml","content":"pin 7: SPI_CLK\n"}`)
	e.mcp.OK("app", worker, "write", `{"path":"boards/io/x.txt","content":"x"}`)

	if out := e.mcp.OK("app", worker, "request_change", `{"target":"iface:a","text":"swap pin 7"}`); !strings.Contains(out, "Change c1 is open. The holder of iface:a has a notice.") {
		t.Errorf("request_change = %q", out)
	}
	if notes := e.notices(owner); !hasNotice(notes, `change c1 asks for a change to iface:a, which you hold: "swap pin 7"`) {
		t.Errorf("the owner's notices = %q", notes)
	}
	if notes := e.notices(owner); len(notes) != 0 {
		t.Errorf("a notice comes once: %q", notes)
	}
	if out := e.mcp.OK("app", worker, "request_change", `{"target":"iface:b","text":"rename"}`); !strings.Contains(out, "No live session holds iface:b") {
		t.Errorf("a change to a free unit = %q", out)
	}
	e.refused(owner, "request_change", `{"target":"iface:a","text":"x"}`, "you hold iface:a")
	e.refused(worker, "request_change", `{"target":"board:main","text":"x"}`, "board:main is not a shared unit")
	e.refused(worker, "request_change", `{"target":"nothing","text":"x"}`, "nothing is not a unit")
	e.refused(worker, "request_change", `{"target":"iface:a","text":" "}`, "text must have")
	e.refused(worker, "request_change", `{"target":"iface:a","text":"x","patch":"`+strings.Repeat("p", maxPatch+1)+`"}`, "patch must be")
	e.refused(worker, "request_change", `{"target":"iface:a","txt":"x"}`, "unknown field")

	checkRequests(t, e, owner, worker, late)
	checkVersions(t, e, owner, worker, late)
}

// checkRequests checks the open request c1 from worker to owner.
func checkRequests(t *testing.T, e *env, owner, worker, late string) {
	t.Helper()
	var listed changeList
	if err := json.Unmarshal([]byte(e.mcp.OK("app", late, "list_changes", `{"target":"iface:a","status":"open"}`)), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Changes) != 1 || listed.Changes[0].ID != "c1" || listed.Changes[0].From != worker || !strings.HasPrefix(listed.Changes[0].Branch, "agent/") {
		t.Errorf("list_changes = %+v", listed.Changes)
	}
	e.refused(worker, "resolve_change", `{"id":"c1","status":"accepted"}`, "only the holder of iface:a or the lead")
	e.refused(owner, "resolve_change", `{"id":"c9","status":"accepted"}`, "there is no change c9")
	e.refused(owner, "resolve_change", `{"id":"c1","status":"done"}`, "status must be")
	if st := e.mcp.Status("app", owner, Name); !slices.Equal(toStrings(st["changesToYou"]), []string{"c1"}) {
		t.Errorf("the owner's status = %v", st)
	}
	if st := e.mcp.Status("app", worker, Name); !slices.Equal(toStrings(st["changesFromYou"]), []string{"c1", "c2"}) {
		t.Errorf("the worker's status = %v", st)
	}
}

// checkStaleness checks what a stale unit may not do: submit, and with staleness "push", push its files.
func checkStaleness(t *testing.T, e *env, worker string) {
	t.Helper()
	e.refused(worker, "unit_submit", `{"unit":"board:io"}`, "board:io is not ready: it needs iface:a version 1 (you have 0). Call sync_shared")
	branch, _ := e.mcp.Status("app", worker, "workspace")["branch"].(string)
	p := gateway.Project{Name: "app", Kind: "eda", BaseBranch: "main"}
	var pol gate.Policy
	if err := e.cap.Policy(t.Context(), p, branch, &pol); err != nil || len(pol.DeniedPaths) != 0 {
		t.Errorf("staleness submit: denied %v, %v", pol.DeniedPaths, err)
	}
	e.cap.cfg.Staleness = gateway.StalePush
	defer func() { e.cap.cfg.Staleness = gateway.StaleSubmit }()
	pol = gate.Policy{}
	if err := e.cap.Policy(t.Context(), p, branch, &pol); err != nil || !slices.Equal(pol.DeniedPaths, []string{"boards/io/"}) {
		t.Errorf("staleness push: denied %v, %v", pol.DeniedPaths, err)
	}
	pol = gate.Policy{}
	if err := e.cap.Policy(t.Context(), p, "agent/other", &pol); err != nil || len(pol.DeniedPaths) != 0 {
		t.Errorf("staleness push, another branch: denied %v, %v", pol.DeniedPaths, err)
	}
}

// submitted checks that a unit that is no longer stale may be submitted.
func submitted(t *testing.T, e *env, worker string) {
	t.Helper()
	if out := e.mcp.OK("app", worker, "unit_submit", `{"unit":"board:io"}`); !strings.Contains(out, "board:io is ready for review") {
		t.Errorf("unit_submit after the sync = %q", out)
	}
}

// checkVersions saves version 1 of iface:a, resolves c1, and takes the version in the other sessions.
func checkVersions(t *testing.T, e *env, owner, worker, late string) {
	t.Helper()
	// The owner saves: version 1 of iface:a. The board that the worker holds goes stale.
	e.mcp.OK("app", owner, "workspace_save", `{"message":"swap pin 7"}`)
	if notes := e.notices(worker); !hasNotice(notes, "iface:a changed from version 0 to 1 on branch agent/") || !hasNotice(notes, "Your unit board:io needs it") {
		t.Errorf("the worker's notices = %q", notes)
	}
	st := e.mcp.Status("app", worker, Name)
	if b, _ := json.Marshal(st["stale"]); string(b) != `{"board:io":[{"from":0,"shared":"iface:a","to":1}]}` {
		t.Errorf("stale = %s", b)
	}
	checkStaleness(t, e, worker)
	e.mcp.OK("app", owner, "workspace_save", `{"message":"nothing new"}`)
	var pol gate.Policy
	if err := e.cap.Policy(t.Context(), gateway.Project{Name: "app"}, "agent/x", &pol); err != nil {
		t.Fatal(err)
	}
	blob := gittest.Run(t, e.workdir(owner), "hash-object", "interfaces/a.yaml")
	if len(pol.Shared) != 1 || pol.Shared["interfaces/a.yaml"] != blob {
		t.Errorf("policy = %v, the blob is %s", pol.Shared, blob)
	}

	if out := e.mcp.OK("app", owner, "resolve_change", `{"id":"c1","status":"accepted","note":"done"}`); out != "Change c1 is accepted." {
		t.Errorf("resolve_change = %q", out)
	}
	if notes := e.notices(worker); !hasNotice(notes, `your change c1 to iface:a is accepted. Note: "done".`) {
		t.Errorf("the worker's notices = %q", notes)
	}
	e.refused(owner, "resolve_change", `{"id":"c1","status":"rejected"}`, "change c1 is accepted already")

	// The worker takes the new version.
	if out := e.mcp.OK("app", worker, "sync_shared", `{"unit":"iface:a"}`); !strings.Contains(out, "iface:a version 1") || !strings.Contains(out, ": 1 files") {
		t.Errorf("sync_shared = %q", out)
	}
	if b, err := os.ReadFile(filepath.Join(e.workdir(worker), "interfaces", "a.yaml")); err != nil || string(b) != "pin 7: SPI_CLK\n" {
		t.Errorf("the synced file = %q, %v", b, err)
	}
	if st := e.mcp.Status("app", worker, Name); len(st["stale"].(map[string]any)) != 0 {
		t.Errorf("after the sync, stale = %v", st["stale"])
	}
	if marks := e.staleOnDisk(); len(marks["board:io"]) != 0 {
		t.Errorf("after the sync, the saved state still marks board:io: %v", marks)
	}
	submitted(t, e, worker)
	e.refused(worker, "sync_shared", `{"unit":"iface:b"}`, "iface:b has no published version")
	e.refused(worker, "sync_shared", `{"unit":"board:main"}`, "not a shared unit")

	checkLateSave(t, e, late)

	var list changeList
	if err := json.Unmarshal([]byte(e.mcp.OK("app", late, "list_changes", `{}`)), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Changes) != 2 || list.Changes[0].ID != "c2" || list.Changes[1].Status != StatusAccepted || list.Changes[1].ResolvedBy != owner {
		t.Errorf("list_changes = %+v", list.Changes)
	}
	if st := e.saved(); st.Format != 1 {
		t.Errorf("saved state = %+v", st)
	}
}

// checkLateSave checks that a session that already has the version clears its mark when it saves.
func checkLateSave(t *testing.T, e *env, late string) {
	t.Helper()
	e.mcp.OK("app", late, "sync_shared", `{"unit":"iface:a"}`)
	e.mcp.OK("app", late, "write", `{"path":"boards/main/y.txt","content":"y"}`)
	if st := e.mcp.Status("app", late, Name); len(st["stale"].(map[string]any)) != 1 {
		t.Errorf("board:main is stale before the save: %v", st["stale"])
	}
	e.mcp.OK("app", late, "workspace_save", `{"message":"board main"}`)
	if st := e.mcp.Status("app", late, Name); len(st["stale"].(map[string]any)) != 0 {
		t.Errorf("after the save, stale = %v", st["stale"])
	}
	if marks := e.staleOnDisk(); len(marks["board:main"]) != 0 {
		t.Errorf("after the save, the saved state still marks board:main: %v", marks)
	}
}

// staleOnDisk gives the stale marks in the saved state: what a restarted gateway would load.
func (e *env) staleOnDisk() map[string][]Stale { return e.saved().Stale }

// saved gives the project's shared state as the store has it.
func (e *env) saved() State {
	e.mcp.T.Helper()
	st, found, err := sharedStates.Read(e.mcp.T.Context(), e.cap.store.states.Store, "app")
	if err != nil || !found {
		e.mcp.T.Fatalf("saved state: found %v, %v", found, err)
	}
	return st
}

type changeList struct {
	Changes []Change `json:"changes"`
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestWriteStaysInTheWorkTree(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	gittest.Run(t, dir, "init", "--quiet", "--bare", "c.git")
	cache := filepath.Join(dir, "c.git")
	id := strings.TrimSpace(gittest.Run(t, dir, "--git-dir", cache, "hash-object", "-w", "--stdin"))
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "interfaces")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files := map[string]entry{"interfaces/sub/a.yaml": {id: id}}
	if err := write(t.Context(), gitx.Git{}, cache, root, []string{"interfaces/sub/"}, files); err == nil {
		t.Error("a write through a link out of the work tree must fail")
	}
	if names, _ := os.ReadDir(outside); len(names) != 0 {
		t.Errorf("the write left %v outside", names)
	}
}

func TestAVersionThatGitCannotReadLeavesTheWorkTree(t *testing.T) {
	t.Parallel()
	dir, work := t.TempDir(), t.TempDir()
	gittest.Run(t, dir, "init", "--quiet", "--bare", "c.git")
	cache := filepath.Join(dir, "c.git")
	id := strings.TrimSpace(gittest.Run(t, dir, "--git-dir", cache, "hash-object", "-w", "--stdin"))
	if err := os.WriteFile(filepath.Join(work, "a.yaml"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files := map[string]entry{"a.yaml": {id: id}, "b.yaml": {id: strings.Repeat("1", 40)}}

	err = write(t.Context(), gitx.Git{}, cache, root, []string{"a.yaml", "b.yaml"}, files)

	if b, readErr := root.ReadFile("a.yaml"); err == nil || readErr != nil || string(b) != "mine" {
		t.Errorf("write = %v; the file of the session is now %q, %v", err, b, readErr)
	}
}

func TestPublishKeepsGoneFiles(t *testing.T) {
	t.Parallel()
	c := &Capability{Now: time.Now}
	st := &State{Format: 1, Next: 1}
	base := map[string]string{"i/a": "1", "i/b": "2"}
	ev := gateway.Event{Branch: "agent/x", Commit: strings.Repeat("f", 40)}
	if _, ok := c.publish(st, "iface:a", map[string]string{"i/a": "1", "i/b": "2"}, ev, base); ok {
		t.Error("the base branch's files are no new version")
	}
	n, ok := c.publish(st, "iface:a", map[string]string{"i/a": "3"}, ev, base)
	if !ok || n != (Stale{Shared: "iface:a", From: 0, To: 1}) || !slices.Equal(st.Units["iface:a"].Gone, []string{"i/b"}) {
		t.Errorf("version 1 = %+v, %+v", n, st.Units["iface:a"])
	}
	n, ok = c.publish(st, "iface:a", map[string]string{"i/b": "4"}, ev, base)
	if !ok || n.To != 2 || !slices.Equal(st.Units["iface:a"].Gone, []string{"i/a"}) {
		t.Errorf("version 2 = %+v, %+v", n, st.Units["iface:a"])
	}
	var pol gate.Policy
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := newStore(&gateway.Config{StateDir: dir}, db, nil)
	if err := s.with(t.Context(), "app", func(x *State) (bool, error) { *x = *st; return true, nil }); err != nil {
		t.Fatal(err)
	}
	if err := (&Capability{store: s}).Policy(t.Context(), gateway.Project{Name: "app"}, "agent/y", &pol); err != nil {
		t.Fatal(err)
	}
	if pol.Shared["i/b"] != "4" || pol.Shared["i/a"] != strings.Repeat("0", 40) {
		t.Errorf("policy = %v", pol.Shared)
	}
	st.mark("board:x", "iface:a", 0, 1)
	st.mark("board:x", "iface:a", 1, 2)
	if st.Stale["board:x"][0] != (Stale{Shared: "iface:a", From: 0, To: 2}) {
		t.Errorf("a second mark keeps From: %+v", st.Stale)
	}
	if !st.clear("board:x", "iface:a") || st.clear("board:x", "iface:a") || st.Stale["board:x"] != nil {
		t.Errorf("clear: %+v", st.Stale)
	}
}

func TestLeadResolvesAndPlanRequires(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := &Capability{cfg: gateway.SharedConfig{Units: []string{"iface:*"}}}
	list := []units.Unit{{ID: "sheet:p", Requires: []string{"iface:a", "board:io"}}, {ID: "iface:a"}}
	if !c.needs(list, "sheet:p", "iface:a") || c.needs(list, "sheet:p", "board:io") || c.needs(list, "iface:a", "iface:a") || c.needs(list, "none", "iface:a") {
		t.Error("needs from the plan")
	}
	owner, lead, worker := e.open(), e.open(), e.open()
	e.mcp.OK("app", owner, "write", `{"path":"interfaces/a.yaml","content":"x"}`)
	e.mcp.OK("app", worker, "request_change", `{"target":"iface:a","text":"please"}`)
	if err := e.cap.units.SetLead(t.Context(), "app", lead, ""); err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", lead, "resolve_change", `{"id":"c1","status":"rejected","note":"no"}`)
	if notes := e.notices(worker); !hasNotice(notes, "your change c1 to iface:a is rejected") {
		t.Errorf("the worker's notices = %q", notes)
	}
}

func TestListChangesShowsRecordConflicts(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, `"workspace","units","shared","records"`,
		kindConfig+`,"records":{"tools":[{"tool":"echo","record":"name","addr":"address","value":"name"}]}`)
	file := filepath.Join(e.state, "projects", "app", "records.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	state := `{"conflicts":[{"dir":"notes/","conflicts":[{"addr":"0x10","kind":"name","records":[{"id":"a/1","addr":"0x10","kind":"name","value":"x","session":"a","ts":"2026-01-01T00:00:00Z"}]}]}]}`
	if err := os.WriteFile(file, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	sid := e.open()
	if out := e.mcp.OK("app", sid, "list_changes", `{}`); !strings.Contains(out, `"recordConflicts":[{"dir":"notes/"`) {
		t.Errorf("list_changes = %s", out)
	}
}

func TestTheNextHolderOfASharedUnitCannotUndoItsVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	e.mcp.OK("app", a, "write", `{"path":"interfaces/a.yaml","content":"v1\n"}`)
	e.mcp.OK("app", a, "workspace_save", `{"message":"v1"}`)
	e.mcp.OK("app", a, "release_unit", `{"unit":"iface:a"}`)

	// The next holder starts from the base branch, which does not have version 1.
	b := e.open()
	e.mcp.OK("app", b, "write", `{"path":"interfaces/a.yaml","content":"old and more\n"}`)
	texts, _ := e.mcp.CallAll("app", b, "workspace_save", `{"message":"b"}`)

	if v := e.saved().Units["iface:a"]; v == nil || v.Number != 1 {
		t.Fatalf("a branch without version 1 published %+v", v)
	}
	if !hasNotice(append(texts, e.notices(b)...), "it does not have its latest version") {
		t.Error("the holder is not told why nothing was published")
	}
	// After sync_shared, its next save is version 2.
	e.mcp.OK("app", b, "sync_shared", `{"unit":"iface:a"}`)
	e.mcp.OK("app", b, "write", `{"path":"interfaces/a.yaml","content":"v2\n"}`)
	e.mcp.OK("app", b, "workspace_save", `{"message":"v2"}`)
	if v := e.saved().Units["iface:a"]; v == nil || v.Number != 2 {
		t.Errorf("after sync_shared = %+v", v)
	}
}

// A new version can come while sync_shared writes the one before it. The unit then still needs the new one.
func TestASyncOfAnOldVersionKeepsTheStaleMark(t *testing.T) {
	t.Parallel()
	st := &State{Units: map[string]*Version{"iface:a": {Number: 2}}}
	st.mark("board:io", "iface:a", 0, 2)

	changed := st.took([]string{"board:io"}, "iface:a", 1, "agent/x")

	if changed || len(st.Stale["board:io"]) != 1 || len(st.Units["iface:a"].Branches) != 0 {
		t.Errorf("after a sync of version 1, changed %v: %+v, %+v", changed, st.Stale, st.Units["iface:a"])
	}
	if !st.took([]string{"board:io"}, "iface:a", 2, "agent/x") || len(st.Stale) != 0 {
		t.Errorf("after a sync of version 2 = %+v", st.Stale)
	}
}

// The branch is noted already, so only the units decide whether the state changed. The last unit has no mark.
func TestASyncClearsTheMarkOfEachHeldUnit(t *testing.T) {
	t.Parallel()
	st := &State{Units: map[string]*Version{"iface:a": {Number: 1, Branches: []string{"agent/x"}}}}
	st.mark("board:io", "iface:a", 0, 1)
	st.mark("board:main", "iface:a", 0, 1)

	changed := st.took([]string{"board:io", "board:main", "iface:b"}, "iface:a", 1, "agent/x")

	if !changed || len(st.Stale) != 0 {
		t.Errorf("after the sync, changed %v, stale %+v", changed, st.Stale)
	}
}

func TestAnEmptyFileOfAVersionIsWritten(t *testing.T) {
	t.Parallel()
	cache := gittest.Remote(t, map[string]string{"interfaces/a.yaml": "", "interfaces/b.yaml": "b\n"})
	commit := strings.TrimSpace(gittest.Run(t, cache, "rev-parse", "refs/heads/main"))
	files, err := tree(t.Context(), gitx.Git{}, cache, commit, []string{"interfaces/"})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	root, err := os.OpenRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	err = write(t.Context(), gitx.Git{}, cache, root, []string{"interfaces/"}, files)

	a, aErr := root.ReadFile("interfaces/a.yaml")
	b, bErr := root.ReadFile("interfaces/b.yaml")
	if err != nil || aErr != nil || bErr != nil || len(a) != 0 || string(b) != "b\n" {
		t.Errorf("write = %v; the files are %q, %v and %q, %v", err, a, aErr, b, bErr)
	}
}

func TestAnObjectThatIsNotAFileIsNotContent(t *testing.T) {
	t.Parallel()
	cache := gittest.Remote(t, gittest.Files("interfaces/a.yaml"))
	folder := strings.TrimSpace(gittest.Run(t, cache, "rev-parse", "refs/heads/main:interfaces"))

	got, err := contents(t.Context(), gitx.Git{}, cache, map[string]entry{"interfaces/a.yaml": {id: folder}})

	if err == nil {
		t.Errorf("a folder was read as a file: %q", got)
	}
}

func TestASharedUnitThatIsAsOnTheBaseBranchIsNotAVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.open()
	same, err := os.ReadFile(filepath.Join(e.workdir(sid), "interfaces", "a.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]string{"path": "interfaces/a.yaml", "content": string(same)})
	if err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", sid, "write", string(args))
	e.mcp.OK("app", sid, "write", `{"path":"notes.txt","content":"x"}`)
	other := e.open()
	e.mcp.OK("app", other, "write", `{"path":"boards/main/x.txt","content":"x"}`)

	e.mcp.OK("app", sid, "workspace_save", `{"message":"a note"}`)

	if notes := e.notices(other); hasNotice(notes, "iface:a changed") {
		t.Errorf("a save without a change of iface:a published a version: %q", notes)
	}
}
