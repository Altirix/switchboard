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

// sessionDir makes the directory of a session of project p, as a gateway that stopped would leave it.
func (e *env) sessionDir(project, id string, files map[string]string) string {
	e.t.Helper()
	dir := filepath.Join(e.cfg.StateDir, "projects", project, "sessions", id)
	must(e.t, os.MkdirAll(dir, 0o700))
	for name, body := range files {
		writeFile(e.t, filepath.Join(dir, name), body)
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
	root, err := os.OpenRoot(e.srv.session(sid).Dir())
	must(t, err)
	defer root.Close()
	b, err := root.ReadFile(recordFile)
	var rec sessionRecord
	if err == nil {
		err = json.Unmarshal(b, &rec)
	}
	if err != nil || rec.ID != sid || rec.Project != "p" || rec.Client != "tester" {
		t.Errorf("record %+v: %v", rec, err)
	}
}

func TestRecoverOrphan(t *testing.T) {
	t.Parallel()
	f := &fakeCap{}
	e := capEnv(t, f)
	dir := e.sessionDir("p", "S0099", map[string]string{recordFile: record(t, "S0099")})
	n, err := e.srv.Recover()
	if n != 1 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if got := e.waitEnd("S0099"); got != "ended: orphaned" {
		t.Errorf("orphan: %q", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory must go: %v", err)
	}
	if got := strings.Join(f.seen(), ","); got != "recover old client,end orphaned,release" {
		t.Errorf("hooks: %s", got)
	}
}

func TestRecoverHookErrorParks(t *testing.T) {
	t.Parallel()
	f := &fakeCap{recoverErr: errors.New("no state")}
	e := capEnv(t, f)
	e.sessionDir("p", "S0099", map[string]string{recordFile: record(t, "S0099")})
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
	e.sessionDir("p", "S0001", map[string]string{parkedFile: string(parked)})
	e.sessionDir("p", "S0002", nil)
	e.sessionDir("p", "S0003", map[string]string{recordFile: "{"})
	e.sessionDir("p", "S0004", map[string]string{recordFile: record(t, "S0005")})
	e.sessionDir("gone", "S0006", map[string]string{recordFile: record(t, "S0006")})
	e.sessionDir("p", "S0007", map[string]string{parkedFile: "{"})
	n, err := e.srv.Recover()
	if n != 0 || err == nil || !strings.Contains(err.Error(), "S0007") {
		t.Errorf("Recover = %d, %v", n, err)
	}
	reasons := map[string]string{}
	for _, p := range e.parked() {
		reasons[p.Session] = p.Reason
	}
	want := map[string]string{"S0001": "idle", "S0002": "orphaned", "S0003": "orphaned", "S0004": "orphaned", "S0006": "orphaned"}
	if len(reasons) != len(want) {
		t.Errorf("parked = %v", reasons)
	}
	for id, r := range want {
		if reasons[id] != r {
			t.Errorf("%s: reason %q, want %q", id, reasons[id], r)
		}
	}
}
