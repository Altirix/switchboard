package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSessionsForThePortal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	a, b := e.open(), e.open()
	e.tool(b, "whoami")
	all := e.srv.Sessions("")
	if len(all) != 2 || e.srv.Live("p") != 2 || e.srv.Live("other") != 0 {
		t.Fatalf("sessions = %+v", all)
	}
	if len(e.srv.Sessions("other")) != 0 {
		t.Error("no sessions for another project")
	}
	info, err := e.srv.SessionByID(b)
	if err != nil || info.Session != b || len(info.Calls) != 1 || info.Calls[0].Tool != "whoami" || info.Calls[0].Result != "ok" {
		t.Errorf("session = %+v, %v", info, err)
	}
	if info.Branch() != "" {
		t.Errorf("a scratch session has no branch: %q", info.Branch())
	}
	if _, err := e.srv.SessionByID("none"); !errors.Is(err, ErrNoSession) {
		t.Errorf("unknown session = %v", err)
	}
	for _, f := range []func(string) error{
		func(id string) error { return e.srv.EndSession(id, "x") },
		e.srv.RestartSession, e.srv.DiscardParked,
	} {
		if err := f("none"); !errors.Is(err, ErrNoSession) {
			t.Errorf("unknown session = %v", err)
		}
	}
	if err := e.srv.RestartSession(a); err == nil {
		t.Error("restart of a new session")
	}
	if err := e.srv.RestartSession(b); err != nil {
		t.Errorf("restart = %v", err)
	}
	if err := e.srv.DiscardParked(a); !errors.Is(err, ErrNoSession) {
		t.Errorf("discard a live session = %v", err)
	}
	kinds := e.srv.Kinds()
	if len(kinds) != 1 || kinds[0].Name != "p" || kinds[0].Live != 2 || kinds[0].Tools == 0 {
		t.Errorf("kinds = %+v", kinds)
	}
	must(t, e.srv.EndSession(a, "portal"))
	e.waitEnd(a)
	if e.srv.Live("p") != 1 {
		t.Errorf("live = %d after an end", e.srv.Live("p"))
	}
}

func TestCallsAreCapped(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	s := e.srv.session(sid)
	for i := range maxCalls + 5 {
		s.recordCall(Call{Tool: "t", Size: i})
	}
	calls := s.info().Calls
	if len(calls) != maxCalls || calls[0].Size != maxCalls+4 || calls[maxCalls-1].Size != 5 {
		t.Errorf("calls = %d, newest %d, oldest %d", len(calls), calls[0].Size, calls[len(calls)-1].Size)
	}
}

func TestParkedSessionsForThePortal(t *testing.T) {
	t.Parallel()
	f := &fakeCap{endErr: errors.New("push refused")}
	e := capEnv(t, f)
	live, parked := e.open(), e.open()
	e.tool(parked, "whoami")
	e.clock.Add(time.Minute)
	e.tool(live, "whoami")
	ps := e.srv.session(parked)
	if ps.Parked() || e.srv.session(live).Parked() {
		t.Error("a live session is not parked")
	}
	ps.end("test")
	if !ps.Parked() {
		t.Error("the session ended parked")
	}
	got := e.srv.Sessions("p")
	if len(got) != 2 || got[0].Session != parked || got[0].State != StateParked || got[1].Session != live {
		t.Fatalf("a parked session comes first: %+v", got)
	}
	p := got[0]
	if p.Reason != "test" || !strings.Contains(p.Error, "push refused") || p.Ended.IsZero() {
		t.Errorf("parked = %+v", p)
	}
	if info, err := e.srv.SessionByID(parked); err != nil || info.State != StateParked {
		t.Errorf("parked by id = %+v, %v", info, err)
	}
	dir := filepath.Join(e.cfg.StateDir, "projects", "p", "sessions", parked)
	saved, _, err := parkedSessions.Read(t.Context(), e.srv.State(), parked)
	if err != nil || saved.Session != parked || saved.Reason != "test" {
		t.Errorf("parked = %+v, %v", saved, err)
	}
	must(t, e.srv.DiscardParked(parked))
	for _, d := range []string{dir, filepath.Join(e.cfg.StateDir, "projects", "p", "private", parked)} {
		if _, err := os.Stat(d); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("discard removes %s: %v", d, err)
		}
	}
	if _, err := e.srv.SessionByID(parked); !errors.Is(err, ErrNoSession) {
		t.Errorf("a discarded session is gone: %v", err)
	}
}

func TestAudit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.srv.Audit(AuditEntry{Actor: "owner", Action: "project.add", Target: "a"})
	e.srv.Audit(AuditEntry{Actor: "owner", Action: "project.remove", Target: "a", Result: "refused"})
	all := e.srv.AuditTail(10, nil)
	if len(all) != 2 || all[0].Action != "project.remove" || all[1].Result != "ok" || all[1].Time.IsZero() {
		t.Fatalf("tail = %+v", all)
	}
	if got := e.srv.AuditTail(1, nil); len(got) != 1 || got[0].Action != "project.remove" {
		t.Errorf("tail of 1 = %+v", got)
	}
	adds := e.srv.AuditTail(10, func(a AuditEntry) bool { return a.Action == "project.add" })
	if len(adds) != 1 {
		t.Errorf("filtered = %+v", adds)
	}
	root := stateRoot(t, e)
	b, err := root.ReadFile("audit/audit.jsonl")
	if err != nil || strings.Count(string(b), "\n") != 2 || !strings.Contains(string(b), `"ts":`) {
		t.Fatalf("audit file = %s, %v", b, err)
	}
	// A new server loads the file and skips a broken line.
	must(t, root.WriteFile("audit/audit.jsonl", append(b, "not json\n"...), 0o600))
	again := mustNew(t, e.cfg, Options{})
	t.Cleanup(again.Shutdown)
	if got := again.AuditTail(10, nil); len(got) != 2 || got[0].Action != "project.remove" {
		t.Errorf("loaded = %+v", got)
	}
}

func stateRoot(t *testing.T, e *env) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(e.cfg.StateDir)
	must(t, err)
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestAuditKeepsTheNewest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var lines strings.Builder
	for i := range maxAudit + 3 {
		b, _ := json.Marshal(AuditEntry{Action: "a", Target: strings.Repeat("x", i%3), Detail: string(rune('a' + i%26))})
		lines.Write(append(b, '\n'))
	}
	a := &auditLog{path: filepath.Join(dir, "audit.jsonl")}
	writeFile(t, a.path, lines.String())
	if err := a.load(); err != nil || len(a.entries) != maxAudit {
		t.Fatalf("load = %d, %v", len(a.entries), err)
	}
	if a.entries[0].Detail != string(rune('a'+3%26)) {
		t.Errorf("the oldest kept = %+v", a.entries[0])
	}
	e := newEnv(t, nil)
	for range maxAudit + 1 {
		e.srv.Audit(AuditEntry{Action: "x"})
	}
	if got := e.srv.AuditTail(maxAudit+5, nil); len(got) != maxAudit {
		t.Errorf("memory keeps %d", len(got))
	}
}

func TestAuditFileErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := &auditLog{path: dir}
	if err := a.load(); err == nil {
		t.Error("a directory is not an audit file")
	}
	if err := appendLine(filepath.Join(dir, "f", "audit.jsonl"), func() {}); err == nil {
		t.Error("a function cannot be marshalled")
	}
	writeFile(t, filepath.Join(dir, "file"), "")
	if err := appendLine(filepath.Join(dir, "file", "audit.jsonl"), 1); err == nil {
		t.Error("the folder is a file")
	}
	if err := appendLine(dir, 1); err == nil {
		t.Error("the path is a folder")
	}
}

// An agent chooses its client name and tool names, and its server chooses error texts. The gateway keeps each one
// short and printable, and the audit marks the client name as a client, so it cannot pass for an SSO user.
func TestAgentStringsAreBounded(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	name, _ := json.Marshal("owner\u202e\u200b\n" + strings.Repeat("A", 4000))
	r := e.do(http.MethodPost, "", `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":`+string(name)+`}}}`)
	sid := r.header.Get(HeaderSession)
	if r.status != http.StatusOK || sid == "" {
		t.Fatalf("initialize: %d %s", r.status, r.body)
	}
	e.tool(sid, strings.Repeat("t", 4000))
	info, err := e.srv.SessionByID(sid)
	if err != nil || len(info.Calls) != 1 {
		t.Fatalf("session = %+v, %v", info, err)
	}
	c := info.Calls[0]
	if info.Client != "owner   "+strings.Repeat("A", maxClient-12) || len(c.Tool) != maxTool || len(c.Detail) != maxDetail {
		t.Errorf("client %q (%d bytes), tool %d bytes, detail %d bytes", info.Client, len(info.Client), len(c.Tool), len(c.Detail))
	}
	if got := e.srv.AuditTail(1, nil); len(got) != 1 || got[0].Actor != "client:"+info.Client {
		t.Errorf("audit = %+v", got)
	}
}

func TestBounded(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":                "",
		"abc":             "abc",
		"a\tb\x85c\u2066": "a b",
		"abc\u00e9":       "abc",
		"ab\u00e9":        "ab\u00e9",
		"\u200b\ufeffab":  " ",
	} {
		if got := bounded(in, 4); got != want {
			t.Errorf("bounded(%q, 4) = %q, want %q", in, got, want)
		}
	}
}

func TestAVeryLongAuditEntryDoesNotStopTheNextStart(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t)
	before := mustNew(t, cfg, Options{})
	before.Audit(AuditEntry{Action: "project.remove", Project: strings.Repeat("a", 2<<20)})
	before.Audit(AuditEntry{Action: "drain"})

	after, err := New(cfg, Options{State: before.State()})

	must(t, err)
	if got := after.AuditTail(10, nil); len(got) != 1 || got[0].Action != "drain" {
		t.Errorf("%d entries after the start, want only the drain", len(got))
	}
}
