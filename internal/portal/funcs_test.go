package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

func TestHelperEdges(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		45*time.Second - 1: "just now", 45 * time.Second: "1 min ago",
		time.Hour - 1: "60 min ago", time.Hour: "1 h ago",
		48*time.Hour - 1: "47 h ago", 48 * time.Hour: "2 days ago",
	} {
		if got := ago(now.Add(-d), now); got != want {
			t.Errorf("ago(%s) = %q, want %q", d, got, want)
		}
	}
	for n, want := range map[int64]string{
		1023: "1023 B", 1024: "1.0 KiB", 1<<20 - 1: "1024.0 KiB", 1 << 20: "1.0 MiB",
		1<<30 - 1: "1024.0 MiB", 1 << 30: "1.0 GiB",
	} {
		if got := size(n); got != want {
			t.Errorf("size(%d) = %q, want %q", n, got, want)
		}
	}
	if short("123456789012") != "123456789012" || short("1234567890123") != "1234…0123" {
		t.Errorf("short = %q, %q", short("123456789012"), short("1234567890123"))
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
		"a b": http.StatusOK, "a\x1fb": http.StatusUnauthorized, "a\x7fb": http.StatusUnauthorized, "a~b": http.StatusOK,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/kinds", nil)
		r.RemoteAddr = "127.0.0.1:5000"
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
	// Capacity counts app (2), one (1) and the notes kind (3).
	e.addProject("app", "code")
	if _, err := e.srv.AddProject(gateway.Project{Name: "one", Kind: "code", MaxSessions: 1}); err != nil {
		t.Fatal(err)
	}
	e.mcp.Open("app", "")
	e.mcp.Open("one", "")
	body := e.get("/", http.StatusOK)
	contains(t, body, "2 of 6", "one: 1 of 1 sessions")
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
	contains(t, e.get("/local/projects/app", http.StatusOK), "workspace, store", "9 B of 4.9 KiB")
	if body := e.get("/local/projects/plain", http.StatusOK); strings.Contains(body, "Quota used") || !strings.Contains(body, "workspace, relay") {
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

	if _, loc := e.form("/local/units/break", url.Values{"project": {"hw"}, "unit": {"sample:fw.bin"}}); loc != "/local/units?project=hw&msg=claim-broken" {
		t.Errorf("break = %s", loc)
	}
	if _, loc := e.form("/local/units/break", url.Values{"project": {"hw"}, "unit": {"sample:fw.bin"}}); loc != "/local/units?project=hw&msg=not-found" {
		t.Errorf("break of a free unit = %s", loc)
	}
	if out, isErr := e.mcp.Call("hw", sid, "claim_unit", `{"unit":"sample:fw.bin"}`); !isErr || !strings.Contains(out, "the owner took") {
		t.Errorf("claim after the break = %s", out)
	}
	e.mcp.OK("hw", sid, "claim_unit", `{"unit":"sample:boot.bin"}`)
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/hw/claims/sample:boot.bin", ""); status != http.StatusNoContent {
		t.Errorf("API break = %d", status)
	}
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/hw/claims/sample:boot.bin", ""); status != http.StatusNotFound {
		t.Errorf("API break of a free unit = %d", status)
	}
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/none/claims/x", ""); status != http.StatusNotFound {
		t.Errorf("API break in no project = %d", status)
	}
	if got := strings.Count(e.get("/api/v1/audit?action=unit.break", http.StatusOK), `"action"`); got != 4 {
		t.Errorf("audited breaks = %d", got)
	}
}

func TestDrain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	contains(t, e.get("/local/projects", http.StatusOK), `href="/local/drain"`)
	contains(t, e.get("/local/drain", http.StatusOK), "Drain host local", "Tester Bot", "Type <code>local</code> to confirm.")
	if _, loc := e.form("/local/drain", url.Values{"confirm": {"other"}}); loc != "/local/drain?msg=name-mismatch" {
		t.Errorf("drain with the wrong name = %s", loc)
	}
	if e.srv.Drained().Draining {
		t.Fatal("a wrong name must not drain")
	}
	if _, loc := e.form("/local/drain", url.Values{"confirm": {"local"}}); loc != "/local/drain?msg=draining" {
		t.Errorf("drain = %s", loc)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := e.srv.WaitEvent(ctx, 0, func(ev gateway.Event) bool {
		return ev.Type == gateway.EventSessionEnd && ev.Session == sid
	}); err != nil {
		t.Fatal(err)
	}
	contains(t, e.get("/local/drain", http.StatusOK), "Safe to reset.", "No sessions.", "Resume")
	if got := e.get("/api/v1/drain", http.StatusOK); !strings.Contains(got, `"draining":true`) || !strings.Contains(got, `"safe":true`) {
		t.Errorf("API drain status = %s", got)
	}
	if _, loc := e.form("/local/drain", url.Values{"action": {"resume"}}); loc != "/local/drain?msg=resumed" {
		t.Errorf("resume = %s", loc)
	}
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
