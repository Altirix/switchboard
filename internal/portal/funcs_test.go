package portal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/build"
	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	"github.com/Altirix/switchboard/internal/gateway"
)

func TestHelperEdges(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if short("123456789012") != "123456789012" || short("1234567890123") != "1234…0123" {
		t.Errorf("short = %q, %q", short("123456789012"), short("1234567890123"))
	}
	// A peer can send a session id shorter than the Views page shows, which slice made an error of the whole page.
	if head("abc", 6) != "abc" || head("abcdefgh", 6) != "abcdef" {
		t.Errorf("head = %q, %q", head("abc", 6), head("abcdefgh", 6))
	}
	active := gateway.SessionInfo{Status: gateway.Status{State: gateway.StateBound, LastActive: now.Add(-activeFor + 1)}}
	if uiState(active, now).Key != "active" {
		t.Error("just inside the active time")
	}
	active.LastActive = now.Add(-activeFor)
	if uiState(active, now).Key != "idle" {
		t.Error("at the active time the session is idle")
	}
	left := funcs["left"].(func(gateway.SessionInfo, time.Time) string)
	s := gateway.SessionInfo{Status: gateway.Status{IdleTimeout: "1m0s", LastActive: now.Add(-time.Minute)}}
	if got := left(s, now); got != "0:00" {
		t.Errorf("left at the timeout = %q", got)
	}
	s.LastActive = now.Add(-time.Minute + time.Second)
	if got := left(s, now); got != "0:01" {
		t.Errorf("left one second before = %q", got)
	}
}

func TestAuditFilter(t *testing.T) {
	t.Parallel()
	e := gateway.AuditEntry{Project: "app", Actor: "owner", Action: "project.add"}
	for q, want := range map[string]bool{
		"": true, "project=app": true, "project=other": false,
		"actor=owner": true, "actor=other": false,
		"action=project.add": true, "action=other": false,
		"project=app&actor=owner&action=project.add":   true,
		"project=app&actor=owner&action=other":         false,
		"project=app&actor=other&action=project.add":   false,
		"project=other&actor=owner&action=project.add": false,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/audit?"+q, nil)
		if got := auditFilter(r)(e); got != want {
			t.Errorf("%q = %v, want %v", q, got, want)
		}
	}
}

func TestAuditLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for range 1001 {
		e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "x"})
	}
	for limit, want := range map[string]int{"0": 100, "1": 1, "-1": 100, "1000": 1000, "1001": 100, "x": 100} {
		if got := strings.Count(e.get("/api/v1/audit?limit="+limit, http.StatusOK), `"action"`); got != want {
			t.Errorf("limit %s = %d entries, want %d", limit, got, want)
		}
	}
}

func TestUserEdges(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for user, want := range map[string]int{
		strings.Repeat("u", 200): http.StatusOK, strings.Repeat("u", 201): http.StatusUnauthorized,
		"": http.StatusUnauthorized, "a b": http.StatusOK, "a\x1fb": http.StatusUnauthorized, "a\x7fb": http.StatusUnauthorized, "a~b": http.StatusOK,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/kinds", nil)
		r.RemoteAddr, r.Host = "127.0.0.1:5000", "localhost"
		r.Header.Set(HeaderUser, user)
		w := httptest.NewRecorder()
		e.portal.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("user %q = %d, want %d", user, w.Code, want)
		}
	}
}

func TestOverviewCounts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// Capacity counts app (2), one (1), the browser kind (3) and the notes kind (3).
	e.addProject("app", "code")
	if _, err := e.srv.AddProject(t.Context(), gateway.Project{Name: "one", Kind: "code", MaxSessions: 1}); err != nil {
		t.Fatal(err)
	}
	e.mcp.Open("app", "")
	e.mcp.Open("one", "")
	body := e.get("/", http.StatusOK)
	contains(t, body, "2 of 9", "one: 1 of 1 sessions")
	if strings.Contains(body, "app: 1 of 2 sessions") {
		t.Error("a project below its cap needs nothing")
	}
}

func TestProjectAndSampleDetails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	e.addProject("plain", "flaky")
	upload(t, e, "app", "a.bin", "same")
	upload(t, e, "app", "b.bin", "same")
	upload(t, e, "app", "c.bin", "other")
	contains(t, e.get("/local/projects/app", http.StatusOK), "workspace, store", "Samples quota", "9 B of 4.9 KiB", "3 files.")
	if body := e.get("/local/projects/plain", http.StatusOK); strings.Contains(body, "Samples quota") || !strings.Contains(body, "workspace, relay") {
		t.Error("a project without the store shows no quota, and shows its own kind")
	}
	list, err := e.portal.store.List("app")
	if err != nil {
		t.Fatal(err)
	}
	body := e.get("/local/samples/"+list[0].SHA256+"?project=app", http.StatusOK)
	contains(t, body, "The same content is here as:</strong> <span>b.bin</span>")
	if body := e.get("/local/samples/"+list[2].SHA256+"?project=app", http.StatusOK); strings.Contains(body, "The same content") {
		t.Error("a sample with its own content has no copies")
	}
}

func TestUnits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	contains(t, e.get("/local/units", http.StatusOK), "No project has units.")
	e.addProject("hw", "eda")
	contains(t, e.get("/local/units", http.StatusOK), "Units · hw", "No units yet.")
	upload(t, e, "hw", "fw.bin", "firmware")
	upload(t, e, "hw", "boot.bin", "boot")
	sid := e.mcp.Open("hw", "")
	e.mcp.OK("hw", sid, "claim_unit", `{"unit":"sample:fw.bin"}`)
	body := e.get("/local/units?project=hw", http.StatusOK)
	contains(t, body, "2 units.", "sample:fw.bin", "notes/c3bf47ea/", "Held", "Free", "Tester Bot ("+short(sid)+")", "Break claim")
	if got := e.get("/api/v1/projects/hw/units", http.StatusOK); !strings.Contains(got, `"state":"held"`) || !strings.Contains(got, `"kind":"sample"`) {
		t.Errorf("API units = %s", got)
	}
	e.get("/api/v1/projects/none/units", http.StatusNotFound)
	e.get("/local/units?project=none", http.StatusNotFound)

	// The break saves the holder's work first, and tells the holder.
	e.mcp.OK("hw", sid, "write", `{"path":"notes/c3bf47ea/n.txt","content":"x"}`)
	e.formTo("/local/units?project=hw&msg=claim-broken", "/local/units/break", url.Values{"project": {"hw"}, "unit": {"sample:fw.bin"}})
	if got := e.get("/api/v1/audit?action=unit.break", http.StatusOK); !strings.Contains(got, `"detail":"Saved `) {
		t.Errorf("the break's audit = %s", got)
	}
	if texts, _ := e.mcp.CallAll("hw", sid, "whoami", `{}`); !strings.Contains(strings.Join(texts, "\n"), "the owner took sample:fw.bin from this session. Saved ") {
		t.Errorf("the holder's notice = %v", texts)
	}
	e.formTo("/local/units?project=hw&msg=not-found", "/local/units/break", url.Values{"project": {"hw"}, "unit": {"sample:fw.bin"}})
	if out, isErr := e.mcp.Call("hw", sid, "claim_unit", `{"unit":"sample:fw.bin"}`); !isErr || !strings.Contains(out, "the owner took") {
		t.Errorf("claim after the break = %s", out)
	}
	e.mcp.OK("hw", sid, "claim_unit", `{"unit":"sample:boot.bin"}`)
	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/projects/hw/claims/sample:boot.bin", "")
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/projects/hw/claims/sample:boot.bin", "")
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/projects/none/claims/x", "")
	if got := strings.Count(e.get("/api/v1/audit?action=unit.break", http.StatusOK), `"action"`); got != 4 {
		t.Errorf("audited breaks = %d", got)
	}
	e.formTo("", "/local/units/fix", url.Values{"project": {"hw"}, "unit": {"x"}})

	// A submitted unit shows as ready until the owner marks it reviewed.
	other := e.mcp.Open("hw", "")
	e.mcp.OK("hw", other, "claim_unit", `{"unit":"sample:boot.bin"}`)
	e.mcp.OK("hw", other, "write", `{"path":"notes/x.txt","content":"x"}`)
	if out := e.mcp.OK("hw", other, "unit_submit", `{"unit":"sample:boot.bin"}`); !strings.Contains(out, "is ready for review") {
		t.Fatalf("submit = %s", out)
	}
	contains(t, e.get("/local/units?project=hw", http.StatusOK), "Ready", "Reviewed")
	if got := e.get("/api/v1/projects/hw/units", http.StatusOK); !strings.Contains(got, `"ready":{"unit":"sample:boot.bin"`) {
		t.Errorf("API units = %s", got)
	}
	e.formTo("/local/units?project=hw&msg=reviewed", "/local/units/reviewed", url.Values{"project": {"hw"}, "unit": {"sample:boot.bin"}})
	e.formTo("/local/units?project=hw&msg=not-found", "/local/units/reviewed", url.Values{"project": {"hw"}, "unit": {"sample:boot.bin"}})
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/projects/hw/ready/sample:boot.bin", "")
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/projects/none/ready/x", "")
}

func TestLead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("hw", "eda")
	e.addProject("app", "code")
	sid, other := e.mcp.Open("hw", ""), e.mcp.Open("app", "")
	contains(t, e.get("/local/sessions/"+sid, http.StatusOK), "Make lead")
	if strings.Contains(e.get("/local/sessions/"+other, http.StatusOK), "Make lead") {
		t.Error("a kind without units has no lead button")
	}
	e.formTo("/local/sessions/"+sid+"?msg=lead-set", "/local/sessions/"+sid+"/lead", nil)
	contains(t, e.get("/local/sessions/"+sid, http.StatusOK), "Stop being lead", "</span> Lead</span>")
	contains(t, e.get("/local/units?project=hw", http.StatusOK), "Lead: <a href=\"/local/sessions/"+sid+"\">")
	if got := e.mcp.Status("hw", sid, "units"); got["lead"] != true {
		t.Errorf("status = %v", got)
	}
	e.apiTo(http.StatusBadRequest, http.MethodPost, "/api/v1/sessions/"+other+"/lead", "")
	e.formTo("/local/sessions/"+sid+"?msg=lead-cleared", "/local/sessions/"+sid+"/unlead", nil)
	e.apiTo(http.StatusBadRequest, http.MethodDelete, "/api/v1/sessions/"+sid+"/lead", "")
	e.apiTo(http.StatusAccepted, http.MethodPost, "/api/v1/sessions/"+sid+"/lead", "")
	e.apiTo(http.StatusAccepted, http.MethodDelete, "/api/v1/sessions/"+sid+"/lead", "")
	if got := strings.Count(e.get("/api/v1/audit?action=session.lead", http.StatusOK), `"action"`); got != 3 {
		t.Errorf("audited leads = %d", got)
	}
}

func TestDrain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	contains(t, e.get("/local/projects", http.StatusOK), `href="/local/drain"`)
	contains(t, e.get("/local/drain", http.StatusOK), "Drain host local", "Tester Bot", "Type <code>local</code> to confirm.")
	e.formTo("/local/drain?msg=name-mismatch", "/local/drain", url.Values{"confirm": {"other"}})
	if e.srv.Drained("").Draining {
		t.Fatal("a wrong name must not drain")
	}
	e.formTo("/local/drain?msg=draining", "/local/drain", url.Values{"confirm": {"local"}})
	waitEnd(t, e, sid)
	contains(t, e.get("/local/drain", http.StatusOK), "Safe to reset.", "No sessions.", "Resume")
	if got := e.get("/api/v1/drain", http.StatusOK); !strings.Contains(got, `"draining":true`) || !strings.Contains(got, `"safe":true`) {
		t.Errorf("API drain status = %s", got)
	}
	e.formTo("/local/drain?msg=resumed", "/local/drain", url.Values{"action": {"resume"}})
	if status, body := e.api(http.MethodPost, "/api/v1/drain", ""); status != http.StatusAccepted || !strings.Contains(body, `"draining":true`) {
		t.Errorf("API drain = %d %s", status, body)
	}
	if status, body := e.api(http.MethodDelete, "/api/v1/drain", ""); status != http.StatusOK || !strings.Contains(body, `"draining":false`) {
		t.Errorf("API resume = %d %s", status, body)
	}
	if got := strings.Count(e.get("/api/v1/audit?action=drain", http.StatusOK), `"action"`); got != 2 {
		t.Errorf("audited drains = %d", got)
	}
	if got := strings.Count(e.get("/api/v1/audit?action=drain.resume", http.StatusOK), `"action"`); got != 2 {
		t.Errorf("audited resumes = %d", got)
	}
}

func TestDrainProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	e.addProject("other", "code")
	sid := e.mcp.Open("app", "")
	keep := e.mcp.Open("other", "")
	contains(t, e.get("/local/projects/app", http.StatusOK), `href="/local/projects/app/drain"`)
	contains(t, e.get("/local/projects/app/drain", http.StatusOK), "Drain project app", "Type <code>app</code> to confirm.", `action="/local/projects/app/drain"`)
	e.get("/local/projects/nope/drain", http.StatusNotFound)
	e.formTo("/local/projects/app/drain?msg=name-mismatch", "/local/projects/app/drain", url.Values{"confirm": {"local"}})
	e.formTo("/local/projects/app/drain?msg=project-draining", "/local/projects/app/drain", url.Values{"confirm": {"app"}})
	waitEnd(t, e, sid)
	if e.srv.Drained("").Draining || e.srv.Live("other") != 1 {
		t.Fatalf("a project drain must leave the host and other projects alone: %+v, %s live", e.srv.Drained(""), keep)
	}
	contains(t, e.get("/local/projects/app/drain", http.StatusOK), "Safe to reset.", "Resume")
	contains(t, e.get("/local/projects", http.StatusOK), "Draining")
	if got := e.get("/api/v1/projects/app/drain", http.StatusOK); !strings.Contains(got, `"project":"app"`) || !strings.Contains(got, `"safe":true`) {
		t.Errorf("API project drain status = %s", got)
	}
	e.formTo("/local/projects/app/drain?msg=project-resumed", "/local/projects/app/drain", url.Values{"action": {"resume"}})
	if status, body := e.api(http.MethodPost, "/api/v1/projects/app/drain", ""); status != http.StatusAccepted || !strings.Contains(body, `"draining":true`) {
		t.Errorf("API project drain = %d %s", status, body)
	}
	if status, body := e.api(http.MethodDelete, "/api/v1/projects/app/drain", ""); status != http.StatusOK || !strings.Contains(body, `"draining":false`) {
		t.Errorf("API project resume = %d %s", status, body)
	}
	if status, _ := e.api(http.MethodPost, "/api/v1/projects/nope/drain", ""); status != http.StatusNotFound {
		t.Errorf("API drain of an unknown project = %d", status)
	}
	if got := e.get("/api/v1/audit?action=drain&project=app", http.StatusOK); strings.Count(got, `"action"`) != 2 || !strings.Contains(got, `"target":"app"`) {
		t.Errorf("audited project drains = %s", got)
	}
}

func TestCache(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("fw", "re")
	e.addProject("plain", "code")
	path := "/api/v1/projects/fw/samples/a.bin"
	if !e.apiTo(http.StatusCreated, http.MethodPut, path, "content") {
		return
	}
	// The upload starts the build: onUpload is set.
	e.portal.opt.Cache.Wait()
	var got cachecap.Entry
	_, body := e.api(http.MethodGet, path+"/cache", "")
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.State != build.StateReady || got.Files != 1 {
		t.Fatalf("entry = %s, %v", body, err)
	}
	x, err := e.portal.store.Get("fw", "a.bin")
	if err != nil {
		t.Fatal(err)
	}
	page := "/" + e.cfg.Portal.Host + "/samples/" + x.SHA256 + "?project=fw&name=a.bin"
	contains(t, e.get(page, http.StatusOK), "Analysis cache", "ready", got.Path, "Purge")
	action := "/" + e.cfg.Portal.Host + "/samples/" + x.SHA256 + "/%s?project=fw&name=a.bin"
	e.formTo("msg=cache-purge", fmt.Sprintf(action, "purge"), nil)
	contains(t, e.get(page, http.StatusOK), "Analyse")
	e.formTo("msg=cache-analyse", fmt.Sprintf(action, "analyse"), nil)
	e.portal.opt.Cache.Wait()
	e.apiTo(http.StatusOK, http.MethodDelete, path+"/cache", "")
	e.apiTo(http.StatusAccepted, http.MethodPost, path+"/cache", "")
	e.portal.opt.Cache.Wait()
	e.apiTo(http.StatusNotFound, http.MethodGet, "/api/v1/projects/fw/samples/none.bin/cache", "")
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/fw/samples/none.bin/cache", "")
	// A kind without the cache has no cache section and no cache endpoint.
	e.apiTo(http.StatusCreated, http.MethodPut, "/api/v1/projects/plain/samples/b.bin", "other")
	e.apiTo(http.StatusNotFound, http.MethodGet, "/api/v1/projects/plain/samples/b.bin/cache", "")
	y, err := e.portal.store.Get("plain", "b.bin")
	if err != nil {
		t.Fatal(err)
	}
	if body := e.get("/"+e.cfg.Portal.Host+"/samples/"+y.SHA256+"?project=plain&name=b.bin", http.StatusOK); strings.Contains(body, "Analysis cache") {
		t.Error("a kind without the cache shows a cache")
	}
	e.formTo("msg=refused", "/"+e.cfg.Portal.Host+"/samples/"+y.SHA256+"/analyse?project=plain&name=b.bin", nil)
}

func TestChanges(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	contains(t, e.get("/local/changes", http.StatusOK), "No project has shared units.")
	e.addProject("hw", "iface")
	e.addProject("plain", "code")
	state := `{"format":1,"next":3,"changes":[
		{"id":"c1","target":"iface:a","from":"S1","branch":"agent/x","client":"Tester Bot","text":"swap pin 7","patch":"--- a","status":"open","created":"2026-01-01T00:00:00Z"},
		{"id":"c2","target":"iface:a","from":"S1","text":"rename","status":"open","created":"2026-01-02T00:00:00Z"}]}`
	if err := os.MkdirAll(filepath.Join(e.state, "projects", "hw"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.state, "projects", "hw", "shared.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	e.addProject("empty", "iface")
	contains(t, e.get("/local/changes?project=empty", http.StatusOK), "Changes · empty", "No change requests yet.", ">Changes</a>")
	contains(t, e.get("/local/changes?project=hw", http.StatusOK), "2 change requests", "swap pin 7", "Patch", "agent/x", "Resolve")
	if got := e.get("/api/v1/projects/hw/changes", http.StatusOK); !strings.HasPrefix(got, `[{"id":"c2"`) {
		t.Errorf("API changes = %s", got)
	}
	e.get("/api/v1/projects/plain/changes", http.StatusNotFound)
	e.get("/local/changes?project=plain", http.StatusNotFound)
	e.apiTo(http.StatusBadRequest, http.MethodPost, "/api/v1/projects/hw/changes/c2", `{"status":"done"}`)
	e.apiTo(http.StatusBadRequest, http.MethodPost, "/api/v1/projects/hw/changes/c2", `{"x":1}`)
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/hw/changes/c9", `{"status":"rejected"}`)
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/plain/changes/c1", `{"status":"rejected"}`)
	e.apiTo(http.StatusOK, http.MethodPost, "/api/v1/projects/hw/changes/c2", `{"status":"rejected","note":"no"}`)
	e.formTo("/local/changes?project=hw&msg=change-resolved", "/local/changes/resolve", url.Values{"project": {"hw"}, "id": {"c1"}, "status": {"accepted"}, "note": {"done"}})
	e.formTo("/local/changes?project=hw&msg=refused", "/local/changes/resolve", url.Values{"project": {"hw"}, "id": {"c1"}, "status": {"accepted"}})
	e.formTo("/local/changes?project=hw&msg=not-found", "/local/changes/resolve", url.Values{"project": {"hw"}, "id": {"c9"}, "status": {"accepted"}})
	body := e.get("/local/changes?project=hw", http.StatusOK)
	contains(t, body, "Accepted", "by owner:owner", "done")
	if strings.Contains(body, ">Resolve</button>") {
		t.Error("a resolved change still has a Resolve button")
	}
	if got := strings.Count(e.get("/api/v1/audit?action=change.resolve", http.StatusOK), `"action"`); got != 6 {
		t.Errorf("audited resolves = %d", got)
	}
}

func TestRecordConflicts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("rea", "rec")
	e.addProject("hw", "iface")
	state := `{"conflicts":[{"dir":"notes/","conflicts":[{"addr":"0x10","kind":"name","records":[
		{"id":"a/1","addr":"0x10","kind":"name","value":"init_clock","session":"a","ts":"2026-01-01T00:00:00Z"},
		{"id":"b/1","addr":"0x10","kind":"name","value":"clock_init","session":"b","ts":"2026-01-01T00:00:00Z"}]}]}]}`
	if err := os.MkdirAll(filepath.Join(e.state, "projects", "rea"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.state, "projects", "rea", "records.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	contains(t, e.get("/local/units?project=rea", http.StatusOK), "Record conflicts", "init_clock", "clock_init", "Pick")
	if got := e.get("/api/v1/projects/rea/conflicts", http.StatusOK); !strings.HasPrefix(got, `[{"dir":"notes/"`) {
		t.Errorf("API conflicts = %s", got)
	}
	e.get("/api/v1/projects/hw/conflicts", http.StatusNotFound)
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/rea/picks", `{"id":"c/9"}`)
	e.apiTo(http.StatusBadRequest, http.MethodPost, "/api/v1/projects/rea/picks", `{"x":1}`)
	e.apiTo(http.StatusNoContent, http.MethodPost, "/api/v1/projects/rea/picks", `{"id":"a/1"}`)
	e.formTo("/local/units?project=rea&msg=record-picked", "/local/units/pick", url.Values{"project": {"rea"}, "unit": {"b/1"}})
	e.formTo("/local/units?project=rea&msg=not-found", "/local/units/pick", url.Values{"project": {"rea"}, "unit": {"c/9"}})
	if got := e.get("/api/v1/audit?action=record.pick", http.StatusOK); strings.Count(got, `"action":"record.pick"`) != 4 {
		t.Errorf("audit = %s", got)
	}
}
