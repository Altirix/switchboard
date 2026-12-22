package gateway

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// sessionDir makes the directory of a session of project p, as a gateway that stopped would leave it. The files go
// in the session's private directory.
func (e *env) sessionDir(project, id string, files map[string]string) string {
	e.t.Helper()
	dir := filepath.Join(e.cfg.StateDir, "projects", project, "sessions", id)
	private := filepath.Join(e.cfg.StateDir, "projects", project, "private", id)
	must(e.t, os.MkdirAll(dir, 0o700))
	must(e.t, os.MkdirAll(private, 0o700))
	for name, body := range files {
		writeFile(e.t, filepath.Join(private, name), body)
	}
	return dir
}

// parked gives the parked sessions of every project.
func (e *env) parked() []SessionInfo {
	return slices.DeleteFunc(e.srv.Sessions(""), func(info SessionInfo) bool { return info.State != StateParked })
}

func record(t *testing.T, id string) string {
	t.Helper()
	b, err := json.Marshal(sessionRecord{
		ID: id, Project: "p", Client: "old client", Version: "2025-06-18",
		Created: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	must(t, err)
	return string(b)
}

func TestPrepareWritesTheRecord(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	rec, _, err := sessionRecords.Read(t.Context(), e.srv.State(), e.srv.session(sid).ID())
	if err != nil || rec.ID != sid || rec.Project != "p" || rec.Client != "tester" {
		t.Errorf("record %+v: %v", rec, err)
	}
}

func TestRecoverOrphan(t *testing.T) {
	t.Parallel()
	f := &fakeCap{}
	e := capEnv(t, f)
	dir := e.sessionDir("p", "S0099", map[string]string{"session.json": record(t, "S0099")})
	n, err := e.srv.Recover()
	if n != 1 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if got := e.waitEnd("S0099"); got != "ended: orphaned" {
		t.Errorf("orphan: %q", got)
	}
	for _, d := range []string{dir, filepath.Join(e.cfg.StateDir, "projects", "p", "private", "S0099")} {
		if _, err := os.Stat(d); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s must go: %v", d, err)
		}
	}
	if got := strings.Join(f.seen(), ","); got != "recover old client,end orphaned,release" {
		t.Errorf("hooks: %s", got)
	}
}

func TestRecoverHookErrorParks(t *testing.T) {
	t.Parallel()
	f := &fakeCap{recoverErr: errors.New("no state")}
	e := capEnv(t, f)
	e.sessionDir("p", "S0099", map[string]string{"session.json": record(t, "S0099")})
	if n, err := e.srv.Recover(); n != 0 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	got := e.parked()
	if len(got) != 1 || got[0].Reason != "orphaned" || got[0].Error != "workspace: no state" {
		t.Errorf("parked = %+v", got)
	}
}

func TestRecoverParkedAndUnreadable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	parked, err := json.Marshal(SessionInfo{Status: Status{Session: "S0001", Project: "p", State: StateParked}, Reason: "idle", Error: "push failed"})
	must(t, err)
	e.sessionDir("p", "S0001", map[string]string{"parked.json": string(parked)})
	e.sessionDir("p", "S0002", nil)
	e.sessionDir("p", "S0003", map[string]string{"session.json": "{"})
	e.sessionDir("p", "S0004", map[string]string{"session.json": record(t, "S0005")})
	e.sessionDir("gone", "S0006", map[string]string{"session.json": record(t, "S0006")})
	e.sessionDir("p", "S0007", map[string]string{"parked.json": "{"})
	// A record that cannot be read leaves the session's work, as an orphan that is parked.
	n, err := e.srv.Recover()
	if n != 0 || err != nil {
		t.Errorf("Recover = %d, %v", n, err)
	}
	reasons := map[string]string{}
	for _, p := range e.parked() {
		reasons[p.Session] = p.Reason
	}
	want := map[string]string{"S0001": "idle", "S0002": "orphaned", "S0003": "orphaned", "S0004": "orphaned", "S0006": "orphaned", "S0007": "orphaned"}
	if len(reasons) != len(want) {
		t.Errorf("parked = %v", reasons)
	}
	for id, r := range want {
		if reasons[id] != r {
			t.Errorf("%s: reason %q, want %q", id, reasons[id], r)
		}
	}
}

// A session can write anything in its own directory. Recover reads only the private directory.
func TestRecoverDoesNotTrustTheSessionsDirectory(t *testing.T) {
	t.Parallel()
	f := &fakeCap{}
	e := capEnv(t, f)
	dir := e.sessionDir("p", "S0001", nil)
	rec := record(t, "S0001")
	rec = strings.Replace(rec, `"created"`, `"workdir":"/etc","created"`, 1)
	writeFile(t, filepath.Join(dir, "session.json"), rec)
	parked, err := json.Marshal(SessionInfo{Status: Status{Session: "S0002", Project: "../../..", State: StateParked}, Reason: "idle"})
	must(t, err)
	e.sessionDir("p", "S0002", map[string]string{"parked.json": string(parked)})
	// A private directory with no session directory is a leftover of a crash in the end path.
	leftover := filepath.Join(e.cfg.StateDir, "projects", "p", "private", "S0003")
	must(t, os.MkdirAll(leftover, 0o700))
	if n, err := e.srv.Recover(); n != 0 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if len(f.seen()) != 0 {
		t.Errorf("a record in the session's directory ran hooks: %v", f.seen())
	}
	got := map[string]SessionInfo{}
	for _, p := range e.parked() {
		got[p.Session] = p
	}
	if got["S0001"].Reason != "orphaned" || got["S0002"].Project != "p" || got["S0002"].Reason != "idle" {
		t.Errorf("parked = %+v", got)
	}
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover must go: %v", err)
	}
}

// The private directory holds the git directory of the session's clone, so it must not go before the work tree.
func TestASessionDirectoryThatCannotGoKeepsItsPrivateDirectory(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.StateDir = shortDir(t)
		withRunner(t, c)
	})
	project := filepath.Join(e.srv.cfg.StateDir, "projects", "broken")
	private := privateDir(project, "S1")
	must(t, os.MkdirAll(private, 0o700))
	writeFile(t, filepath.Join(project, "sessions"), "a file, so nothing below it can be deleted")

	err := e.srv.removeSession(project, "S1")

	if _, serr := os.Stat(private); err == nil || serr != nil {
		t.Errorf("err = %v, private directory: %v", err, serr)
	}
}
