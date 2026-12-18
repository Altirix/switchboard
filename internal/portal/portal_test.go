package portal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

func TestNewNeedsAPortal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cfg := e.cfg
	cfg.Portal = nil
	if _, err := New(e.srv, cfg, e.portal.store, Options{}); err == nil {
		t.Error("New without a portal config must fail")
	}
	cfg.Portal = &gateway.PortalListener{TrustedProxies: []string{"nonsense"}}
	if _, err := New(e.srv, cfg, e.portal.store, Options{}); err == nil {
		t.Error("New with a bad proxy must fail")
	}
}

func TestOnlyTheEdgeWithAUser(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	resp := e.do(http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Errorf("a good request: %d %v", resp.StatusCode, resp.Header)
	}
	e.user = "owner"
	e.portal.trusted = nil
	if resp := e.do(http.MethodGet, "/", nil, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("not from the edge: %d", resp.StatusCode)
	}
	r := httptestRequest("bad-address")
	if e.portal.fromEdge(r) {
		t.Error("a bad remote address is not the edge")
	}
	r = httptestRequest("not-an-ip:1")
	if e.portal.fromEdge(r) {
		t.Error("a host name is not the edge")
	}
}

func httptestRequest(remote string) *http.Request {
	r, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	r.RemoteAddr = remote
	return r
}

func TestCSRF(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	body := `{"name":"app","kind":"code"}`
	if resp := e.do(http.MethodPost, "/api/v1/projects", strings.NewReader(body), nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("no header: %d", resp.StatusCode)
	}
	for _, h := range []map[string]string{
		{HeaderRequest: "1", "Origin": "https://evil.example"},
		{HeaderRequest: "1", "Referer": "https://evil.example/page"},
		{HeaderRequest: "1", "Origin": "%%"},
	} {
		if resp := e.do(http.MethodPost, "/api/v1/projects", strings.NewReader(body), h); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%v: %d", h, resp.StatusCode)
		}
	}
	// A form without its token, or with another user's token.
	form := url.Values{"name": {"app"}, "kind": {"code"}}
	if resp := e.do(http.MethodPost, "/local/projects", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("no token: %d", resp.StatusCode)
	}
	form.Set("csrf", e.portal.token("someone else"))
	if resp := e.do(http.MethodPost, "/local/projects", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("another user's token: %d", resp.StatusCode)
	}
	if e.portal.token("a") == e.portal.token("b") {
		t.Error("tokens differ by user")
	}
	e.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/projects", body)
}

func TestProjectsThroughTheAPI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	status, body := e.api(http.MethodPost, "/api/v1/projects", `{"name":"app","kind":"code","repo":"git@example:a/b.git"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"mcpAddress":"https://edge.example/lab/app/mcp"`) {
		t.Errorf("create = %d %s", status, body)
	}
	e.apiTo(http.StatusConflict, http.MethodPost, "/api/v1/projects", `{"name":"app","kind":"code"}`)
	for _, bad := range []string{`{"name":"Bad","kind":"code"}`, `{"name":"x","kind":"none"}`, `{"nope":1}`, `[`} {
		e.apiTo(http.StatusBadRequest, http.MethodPost, "/api/v1/projects", bad)
	}
	var list []ProjectInfo
	if err := json.Unmarshal([]byte(e.get("/api/v1/projects", http.StatusOK)), &list); err != nil || len(list) != 3 {
		t.Errorf("list = %+v, %v", list, err)
	}
	sid := e.mcp.Open("app", "")
	e.apiTo(http.StatusConflict, http.MethodDelete, "/api/v1/projects/app", "")
	e.mcp.End("app", sid)
	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/projects/app", "")
	e.apiTo(http.StatusBadRequest, http.MethodDelete, "/api/v1/projects/notes", "")
	audit := e.get("/api/v1/audit?action=project.create", http.StatusOK)
	if strings.Count(audit, "project.create") != 4 || !strings.Contains(audit, `"actor":"owner"`) {
		t.Errorf("audit = %s", audit)
	}
	if got := e.get("/api/v1/nothing", http.StatusNotFound); !strings.Contains(got, `"error"`) {
		t.Errorf("an unknown API address = %s", got)
	}
}

func TestProjectsThroughThePages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	resp := e.do(http.MethodPost, "/local/projects", strings.NewReader(url.Values{"csrf": {e.portal.token("owner")}, "name": {"Bad"}, "kind": {"code"}, "repo": {"r"}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(resp.Body, "The project was not added.") || !strings.Contains(resp.Body, `value="r"`) {
		t.Errorf("a bad name = %d", resp.StatusCode)
	}
	created := e.do(http.MethodPost, "/local/projects", strings.NewReader(url.Values{"csrf": {e.portal.token("owner")}, "name": {"app"}, "kind": {"code"}, "baseBranch": {"trunk"}, "maxSessions": {"1"}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if created.StatusCode != http.StatusOK || !strings.Contains(created.Body, "Copy the key now.") {
		t.Fatalf("create = %d, want the page with the new scope's key", created.StatusCode)
	}
	contains(t, e.get("/local/projects/app", http.StatusOK), "trunk", "0 of 1")
	e.formTo("/local/projects/app?msg=name-mismatch", "/local/projects/app/remove", url.Values{"confirm": {"wrong"}})
	sid := e.mcp.Open("app", "")
	e.formTo("/local/projects/app?msg=refused", "/local/projects/app/remove", url.Values{"confirm": {"app"}})
	e.mcp.End("app", sid)
	e.formTo("/local/projects?msg=removed", "/local/projects/app/remove", url.Values{"confirm": {"app"}})
	contains(t, e.get("/local/projects/app", http.StatusNotFound), "That project does not exist.")
	// A link cannot put its own text on the page.
	if body := e.get("/?msg=<b>hi</b>", http.StatusOK); strings.Contains(body, "hi</b>") {
		t.Error("an unknown message shows")
	}
}

func TestSessions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	if _, isErr := e.mcp.Call("app", sid, "nope", `{}`); !isErr {
		t.Error("an unknown tool fails")
	}
	contains(t, e.get("/local/sessions", http.StatusOK), sid, "Active", "End with WIP push")
	contains(t, e.get("/local/sessions?state=active&project=app", http.StatusOK), sid)
	contains(t, e.get("/local/sessions?state=parked", http.StatusOK), "No session matches the filter.")
	page := e.get("/local/sessions/"+sid, http.StatusOK)
	contains(t, page, "whoami", "nope", "failed", "Idle end after")
	e.get("/local/sessions/none", http.StatusNotFound)
	if loc := e.do(http.MethodGet, "/sessions?project=app", nil, nil).Header.Get("Location"); loc != "/local/sessions?project=app" {
		t.Errorf("the lab sessions page = %s", loc)
	}
	if loc := e.do(http.MethodGet, "/local/", nil, nil).Header.Get("Location"); loc != "/" {
		t.Errorf("the host root = %s", loc)
	}

	var list []gateway.SessionInfo
	if err := json.Unmarshal([]byte(e.get("/api/v1/projects/app/sessions", http.StatusOK)), &list); err != nil || len(list) != 1 || len(list[0].Calls) != 2 {
		t.Fatalf("sessions = %+v, %v", list, err)
	}
	if list[0].Calls[0].Tool != "nope" || list[0].Calls[0].Result != "failed" || list[0].Calls[1].Result != "ok" {
		t.Errorf("calls = %+v", list[0].Calls)
	}
	e.get("/api/v1/sessions/"+sid, http.StatusOK)
	e.get("/api/v1/sessions/none", http.StatusNotFound)
	if got := e.get("/api/v1/sessions?project=none", http.StatusOK); strings.TrimSpace(got) != "[]" {
		t.Errorf("no sessions = %s", got)
	}

	e.formTo("/local/sessions/"+sid+"?msg=restarted", "/local/sessions/"+sid+"/restart", nil)
	e.formTo("/local/sessions/"+sid+"?msg=refused", "/local/sessions/"+sid+"/restart", nil)
	if status, _ := e.form("/local/sessions/"+sid+"/fly", nil); status != http.StatusBadRequest {
		t.Errorf("an unknown action = %d", status)
	}
	if status, _ := e.form("/local/sessions/"+sid+"/discard", url.Values{"confirm": {sid}}); status != http.StatusBadRequest {
		t.Errorf("discard a live session = %d", status)
	}
	e.formTo("/local/sessions?msg=ended", "/local/sessions/"+sid+"/end", nil)
	waitEnd(t, e, sid)
	e.formTo("/local/sessions?msg=not-found", "/local/sessions/"+sid+"/end", nil)
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/sessions/"+sid+"/end", "")
	if !strings.Contains(e.get("/api/v1/audit?action=session.end", http.StatusOK), sid) {
		t.Error("the end is in the audit")
	}
}

// waitEnd waits for the session_end event of a session. The server parks or removes the session before it sends the event.
func waitEnd(t *testing.T, e *env, sid string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := e.srv.WaitEvent(ctx, 0, func(ev gateway.Event) bool {
		return ev.Type == gateway.EventSessionEnd && ev.Session == sid
	}); err != nil {
		t.Fatal(err)
	}
}

// The page of a parked session says when the gateway deletes it.
func TestAParkedSessionPageSaysWhenItGoes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("fw", "flaky")
	sid := e.mcp.Open("fw", "?branch=agent/x")
	e.mcp.OK("fw", sid, "whoami", `{}`)
	if !e.apiTo(http.StatusAccepted, http.MethodPost, "/api/v1/sessions/"+sid+"/end", "") {
		t.FailNow()
	}
	waitEnd(t, e, sid)
	s, err := e.srv.SessionByID(sid)
	if err != nil {
		t.Fatal(err)
	}

	page := e.get("/local/sessions/"+sid, http.StatusOK)

	contains(t, page, `<time datetime="`+s.DeleteAfter.UTC().Format(time.RFC3339)+`"`, "Then the gateway deletes it.")
}

func TestAParkedSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("fw", "flaky")
	sid := e.mcp.Open("fw", "?branch=agent/x")
	e.mcp.OK("fw", sid, "whoami", `{}`)
	if !e.apiTo(http.StatusAccepted, http.MethodPost, "/api/v1/sessions/"+sid+"/end", "") {
		t.FailNow()
	}
	waitEnd(t, e, sid)
	if s, err := e.srv.SessionByID(sid); err != nil || s.State != gateway.StateParked {
		t.Fatalf("state = %v, %v", s.State, err)
	}
	contains(t, e.get("/", http.StatusOK), "Parked", "fw: agent/x could not finish", "GitHub refused the branch. The work is kept.")
	contains(t, e.get("/local/sessions/"+sid, http.StatusOK), "Parked: an end step failed.", "Discard")
	contains(t, e.get("/local/projects", http.StatusOK), "1 parked")
	if _, err := os.Stat(filepath.Join(e.state, "projects", "fw", "private", sid, "parked.json")); err != nil {
		t.Errorf("parked.json: %v", err)
	}
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/sessions/"+sid+"/restart", "")
	e.formTo("/local/sessions/"+sid+"?msg=name-mismatch", "/local/sessions/"+sid+"/discard", url.Values{"confirm": {"no"}})
	e.formTo("/local/sessions?msg=discarded", "/local/sessions/"+sid+"/discard", url.Values{"confirm": {sid}})
	if _, err := os.Stat(filepath.Join(e.state, "projects", "fw", "sessions", sid)); err == nil {
		t.Error("the folder is gone after a discard")
	}
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/sessions/"+sid, "")
}

func TestDiscardNeedsAParkedSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	if status, body := e.api(http.MethodDelete, "/api/v1/sessions/"+sid, ""); status != http.StatusBadRequest || !strings.Contains(body, "only a parked session") {
		t.Errorf("discard a live session = %d %s", status, body)
	}
}

func upload(t *testing.T, e *env, project, name, content string) (int, string) {
	t.Helper()
	resp := e.do(http.MethodPut, "/api/v1/projects/"+project+"/samples/"+url.PathEscape(name), strings.NewReader(content), map[string]string{HeaderRequest: "1"})
	return resp.StatusCode, resp.Body
}

func TestSamplesThroughTheAPI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	status, body := upload(t, e, "app", "fw.bin", "firmware")
	if status != http.StatusCreated || !strings.Contains(body, `"uploadedBy":"owner"`) {
		t.Fatalf("upload = %d %s", status, body)
	}
	if _, body := upload(t, e, "app", "copy.bin", "firmware"); !strings.Contains(body, `"sameContent":["fw.bin"]`) {
		t.Errorf("a copy = %s", body)
	}
	for _, c := range []struct {
		project, name, content string
		want                   int
	}{
		{"app", "fw.bin", "other", http.StatusConflict},
		{"app", ".x", "other", http.StatusBadRequest},
		{"app", "big", strings.Repeat("x", 1001), http.StatusRequestEntityTooLarge},
		{"none", "x", "x", http.StatusNotFound},
	} {
		if status, _ := upload(t, e, c.project, c.name, c.content); status != c.want {
			t.Errorf("%s/%s = %d, want %d", c.project, c.name, status, c.want)
		}
	}
	var list []store.Sample
	if err := json.Unmarshal([]byte(e.get("/api/v1/projects/app/samples", http.StatusOK)), &list); err != nil || len(list) != 2 {
		t.Errorf("list = %+v, %v", list, err)
	}
	e.get("/api/v1/projects/none/samples", http.StatusNotFound)
}

// A project whose kind has no store takes no samples, as the samples page shows.
func TestNoSamplesForAKindWithoutStore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("fw", "flaky")
	if status, body := upload(t, e, "fw", "x.bin", "hello"); status != http.StatusNotFound || !strings.Contains(body, "has no store") {
		t.Errorf("upload = %d %s", status, body)
	}
	e.get("/api/v1/projects/fw/samples", http.StatusNotFound)
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/projects/fw/samples/x.bin", "")
	if _, err := os.Stat(filepath.Join(e.state, "projects", "fw", "samples.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the store must not change: %v", err)
	}
}

// A project that the owner removes takes its samples, so a new project with the same name starts empty.
func TestARemovedProjectTakesItsSamples(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	if status, body := upload(t, e, "app", "secret.bin", "hello"); status != http.StatusCreated {
		t.Fatalf("upload = %d %s", status, body)
	}
	sid := e.mcp.Open("app", "")
	e.apiTo(http.StatusConflict, http.MethodDelete, "/api/v1/projects/app", "")
	if got := e.get("/api/v1/projects/app/samples", http.StatusOK); !strings.Contains(got, "secret.bin") {
		t.Errorf("a refused remove keeps the samples: %s", got)
	}
	e.mcp.End("app", sid)
	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/projects/app", "")
	e.apiTo(http.StatusCreated, http.MethodPost, "/api/v1/projects", `{"name":"app","kind":"code"}`)
	if got := e.get("/api/v1/projects/app/samples", http.StatusOK); strings.TrimSpace(got) != "[]" {
		t.Errorf("after re-create: %s", got)
	}
}

func TestSampleChangesThroughTheAPI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	if status, _ := upload(t, e, "app", "fw.bin", "firmware"); status != http.StatusCreated {
		t.Fatal(status)
	}
	if status, body := e.api(http.MethodPatch, "/api/v1/projects/app/samples/fw.bin", `{"tags":["firmware"],"notes":"rev 2"}`); status != http.StatusOK || !strings.Contains(body, `"rev 2"`) {
		t.Errorf("patch = %d %s", status, body)
	}
	for body, want := range map[string]int{`{"tags":["Bad"]}`: http.StatusBadRequest, `{"x":1}`: http.StatusBadRequest} {
		e.apiTo(want, http.MethodPatch, "/api/v1/projects/app/samples/fw.bin", body)
	}
	e.apiTo(http.StatusNotFound, http.MethodPatch, "/api/v1/projects/none/samples/fw.bin", `{}`)
	if status, body := e.api(http.MethodPost, "/api/v1/projects/app/samples/fw.bin/verify", ""); status != http.StatusOK || !strings.Contains(body, `"matches":true`) {
		t.Errorf("verify = %d %s", status, body)
	}
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/app/samples/none/verify", "")
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/none/samples/x/verify", "")
	resp := e.do(http.MethodGet, "/api/v1/projects/app/samples/fw.bin/content", nil, nil)
	if resp.Body != "firmware" || !strings.Contains(resp.Header.Get("Content-Disposition"), "fw.bin") {
		t.Errorf("download = %q %v", resp.Body, resp.Header)
	}
	e.get("/api/v1/projects/app/samples/none/content", http.StatusNotFound)
	e.get("/api/v1/projects/none/samples/x/content", http.StatusNotFound)
	if !e.apiTo(http.StatusOK, http.MethodPatch, "/api/v1/projects/app/samples/fw.bin", `{"tags":["no-download"]}`) {
		t.FailNow()
	}
	e.get("/api/v1/projects/app/samples/fw.bin/content", http.StatusForbidden)
	if !strings.Contains(e.get("/api/v1/audit?action=sample.download", http.StatusOK), `"refused"`) {
		t.Error("a refused download is in the audit")
	}
	e.apiTo(http.StatusNoContent, http.MethodDelete, "/api/v1/projects/app/samples/fw.bin", "")
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/projects/app/samples/fw.bin", "")
	e.apiTo(http.StatusNotFound, http.MethodDelete, "/api/v1/projects/none/samples/fw.bin", "")
}

func multipartUpload(t *testing.T, e *env, project, field, name, content string) string {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("note", "ignored")
	if field != "" {
		w, _ := mw.CreateFormFile(field, name)
		_, _ = w.Write([]byte(content))
	}
	_ = mw.Close()
	resp := e.do(http.MethodPost, "/local/samples?project="+project+"&csrf="+e.portal.token(e.user), &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	return resp.Header.Get("Location")
}

func TestSamplesThroughThePages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	loc := multipartUpload(t, e, "app", "file", "fw.bin", "firmware")
	if !strings.HasSuffix(loc, "&name=fw.bin&msg=uploaded") {
		t.Fatalf("upload = %s", loc)
	}
	contains(t, e.get(loc, http.StatusOK), "The sample was uploaded.", "Download", "Verify")
	for _, c := range []struct{ project, field, name, content, msg string }{
		{"app", "file", "copy.bin", "firmware", "duplicate"},
		{"app", "file", "fw.bin", "other", "upload-exists"},
		{"app", "file", "big", strings.Repeat("x", 1001), "upload-too-big"},
		{"app", "file", ".x", "x", "upload-bad-name"},
		{"app", "", "", "", "upload-empty"},
		{"none", "file", "x", "x", "refused"},
	} {
		if loc := multipartUpload(t, e, c.project, c.field, c.name, c.content); !strings.HasSuffix(loc, "msg="+c.msg) {
			t.Errorf("%s/%s = %s", c.project, c.name, loc)
		}
	}
	resp := e.do(http.MethodPost, "/local/samples?project=app&csrf="+e.portal.token(e.user), strings.NewReader("x"), map[string]string{"Content-Type": "text/plain"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("not multipart = %d", resp.StatusCode)
	}

	contains(t, e.get("/local/samples", http.StatusOK), "fw.bin", "copy.bin", "Samples · app")
	e.get("/local/samples?project=none", http.StatusNotFound)
	list, _ := e.portal.store.List("app")
	sum := list[1].SHA256
	page := "/local/samples/" + sum + "?project=app&name=fw.bin"
	contains(t, e.get(page, http.StatusOK), "copy.bin")
	contains(t, e.get("/local/samples/"+sum+"?project=app", http.StatusOK), sum)
	e.get("/local/samples/abc?project=app", http.StatusNotFound)

	base := "/local/samples/" + sum
	q := "?project=app&name=fw.bin"
	e.formTo("msg=verified", base+"/verify"+q, nil)
	e.formTo("msg=saved", base+"/edit"+q, url.Values{"tags": {"Firmware, no-download"}, "notes": {" rev 2 "}})
	x, _ := e.portal.store.Get("app", "fw.bin")
	if strings.Join(x.Tags, ",") != "firmware,no-download" || x.Notes != "rev 2" {
		t.Errorf("sample = %+v", x)
	}
	if body := e.get(page, http.StatusOK); strings.Contains(body, ">Download<") {
		t.Error("no-download hides Download")
	}
	e.formTo("msg=bad-tags", base+"/edit"+q, url.Values{"tags": {"a/b"}})
	e.formTo("msg=saved", base+"/edit"+q, url.Values{"tags": {""}})
	if status, _ := e.form(base+"/fly"+q, nil); status != http.StatusNotFound {
		t.Errorf("an unknown action = %d", status)
	}
	e.formTo("msg=name-mismatch", base+"/delete"+q, url.Values{"confirm": {"no"}})
	e.formTo("/local/samples?project=app&msg=deleted", base+"/delete"+q, url.Values{"confirm": {"fw.bin"}})
	e.formTo("/local/samples?project=app&msg=not-found", base+"/delete"+q, url.Values{"confirm": {"fw.bin"}})
	// The view changed on disk: verify says so.
	cp, _ := e.portal.store.Get("app", "copy.bin")
	_ = os.Chmod(cp.Path, 0o600)
	_ = os.WriteFile(cp.Path, []byte("evil"), 0o600)
	e.formTo("msg=mismatch", "/local/samples/"+sum+"/verify?project=app&name=copy.bin", nil)
	// A broken list fails the actions.
	_ = os.WriteFile(filepath.Join(e.state, "projects", "app", "samples.json"), []byte("{"), 0o600)
	e.formTo("msg=not-found", "/local/samples/"+sum+"/verify?project=app", nil)
}

func TestNoSamplePages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	contains(t, e.get("/local/samples", http.StatusOK), "No project has samples.")
	e.addProject("fw", "flaky")
	contains(t, e.get("/local/samples", http.StatusOK), "No project has samples.")
}

func TestEvents(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.web.URL+"/api/v1/events", nil)
	req.Header.Set(HeaderUser, "owner")
	resp, err := e.web.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("content type = %s", resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	added := false
	for sc.Scan() {
		line := sc.Text()
		if line == ": keep-alive" && !added {
			// The stream is open, so the event cannot come before the subscription.
			added = true
			e.addProject("app", "code")
		}
		if line == "event: project_added" {
			break
		}
	}
	if !added {
		t.Error("no keep-alive before the event")
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestHelpers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		10 * time.Second: "just now", 50 * time.Second: "1 min ago", 4 * time.Minute: "4 min ago",
		3 * time.Hour: "3 h ago", 72 * time.Hour: "3 days ago",
		45*time.Second - 1: "just now", 45 * time.Second: "1 min ago",
		time.Hour - 1: "60 min ago", time.Hour: "1 h ago",
		48*time.Hour - 1: "47 h ago", 48 * time.Hour: "2 days ago",
	} {
		if got := ago(now.Add(-d), now); got != want {
			t.Errorf("ago(%s) = %q, want %q", d, got, want)
		}
	}
	if ago(time.Time{}, now) != "-" {
		t.Error("ago of zero")
	}
	for n, want := range map[int64]string{
		5: "5 B", 2048: "2.0 KiB", 3 << 20: "3.0 MiB", 3 << 30: "3.0 GiB",
		1023: "1023 B", 1024: "1.0 KiB", 1<<20 - 1: "1024.0 KiB", 1 << 20: "1.0 MiB",
		1<<30 - 1: "1024.0 MiB", 1 << 30: "1.0 GiB",
	} {
		if got := size(n); got != want {
			t.Errorf("size(%d) = %q, want %q", n, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0", 999: "999", 18420: "18,420", 1234567: "1,234,567", -1000: "-1,000"} {
		if got := group(n); got != want {
			t.Errorf("group(%d) = %q", n, got)
		}
	}
	if short("abc") != "abc" || short("3f9a0000000000c21e") != "3f9a…c21e" {
		t.Error("short")
	}
	if percent(1, 0) != 0 || percent(5, 10) != 50 || percent(20, 10) != 100 {
		t.Error("percent")
	}
	if _, err := dict("a"); err == nil {
		t.Error("dict with an odd count")
	}
	if _, err := dict(1, 2); err == nil {
		t.Error("dict with a number key")
	}
}

func TestSessionHelpers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s := gateway.SessionInfo{Status: gateway.Status{State: gateway.StateBound, LastActive: now.Add(-2 * time.Minute), IdleTimeout: "30m0s"}}
	for st, want := range map[gateway.State]string{
		gateway.StateNew: "starting", gateway.StateBound: "idle", gateway.StateBroken: "broken",
		gateway.StateEnding: "ending", gateway.StateParked: "parked", gateway.StateEnded: "ended", "odd": "odd",
	} {
		s.State = st
		if got := uiState(s, now).Key; got != want {
			t.Errorf("state %s = %s", st, got)
		}
	}
	s.State, s.LastActive = gateway.StateBound, now.Add(-59*time.Second)
	if uiState(s, now).Key != "active" {
		t.Error("a call 59 s ago is active")
	}
	left := funcs["left"].(func(gateway.SessionInfo, time.Time) string)
	if got := left(s, now); got != "29:01" {
		t.Errorf("left = %s", got)
	}
	s.LastActive = now.Add(-time.Hour)
	if got := left(s, now); got != "0:00" {
		t.Errorf("left after the timeout = %s", got)
	}
	s.IdleTimeout = "x"
	if got := left(s, now); got != "-" {
		t.Errorf("left without a timeout = %s", got)
	}
	if got := (&Portal{cfg: gateway.PortalListener{Host: "h"}}).mcpAddress("p"); got != "https://<edge>/h/p/mcp" {
		t.Errorf("mcpAddress without a base = %s", got)
	}
	if statusOf(errBadRequest) != http.StatusBadRequest || statusOf(os.ErrClosed) != http.StatusInternalServerError {
		t.Error("statusOf")
	}
}

// With no kind that has the store capability, the portal has no sample routes and no Samples link, and its pages
// do not read a store. A page that no kind gives content has no link either.
func TestAPortalWithNoStore(t *testing.T) {
	t.Parallel()
	e := newBareEnv(t, `{"notes":{"server":{"command":["/x"]},"projects":true}}`)
	e.addProject("n", "notes")
	for _, page := range []string{"/", "/local/projects"} {
		body := e.get(page, http.StatusOK)
		for _, absent := range []string{"samples", "units", "changes", "branches", "evidence", "views"} {
			if strings.Contains(body, `href="/local/`+absent+`"`) {
				t.Errorf("%s links to the %s page", page, absent)
			}
		}
	}
	e.get("/local/samples", http.StatusNotFound)
	// The route itself is absent: the mux answers, not the check of the project's kind.
	if body := e.get("/api/v1/projects/n/samples", http.StatusNotFound); strings.Contains(body, "has no store") {
		t.Errorf("the samples API exists with no store: %s", body)
	}
}

func TestSessionOfAnEndpointShowsItsEndpoint(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app/cli", "")
	e.mcp.OK("app/cli", sid, "whoami", `{}`)

	list := e.get("/local/sessions", http.StatusOK)
	page := e.get("/local/sessions/"+sid, http.StatusOK)
	drain := e.get("/local/projects/app/drain", http.StatusOK)

	contains(t, list, sid, "/ cli")
	contains(t, page, "endpoint cli")
	contains(t, drain, "/ cli")
}

func TestProjectShowsTheAddressOfEachEndpoint(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")

	page := e.get("/local/projects/app", http.StatusOK)
	var api []ProjectInfo
	err := json.Unmarshal([]byte(e.get("/api/v1/projects", http.StatusOK)), &api)

	contains(t, page, "Endpoint cli", "https://edge.example/lab/app/cli/mcp")
	if err != nil || len(api) < 2 {
		t.Fatalf("projects = %+v, %v", api, err)
	}
	for _, pr := range api {
		want := map[string]string{"app": "https://edge.example/lab/app/cli/mcp"}[pr.Name]
		if pr.Endpoints["cli"] != want || (want == "" && pr.Endpoints != nil) {
			t.Errorf("%s endpoints = %v", pr.Name, pr.Endpoints)
		}
	}
}
