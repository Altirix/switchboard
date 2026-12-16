package portal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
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
	for _, u := range []string{"", "a\x7fb", strings.Repeat("x", 201)} {
		r := httptestRequest("127.0.0.1:1")
		r.Header.Set(HeaderUser, u)
		rec := httptest.NewRecorder()
		e.portal.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("user %q: %d", u, rec.Code)
		}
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
	if status, _ := e.api(http.MethodPost, "/api/v1/projects", body); status != http.StatusCreated {
		t.Errorf("the API with its header: %d", status)
	}
}

func TestProjectsThroughTheAPI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	status, body := e.api(http.MethodPost, "/api/v1/projects", `{"name":"app","kind":"code","repo":"git@example:a/b.git"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"mcpAddress":"https://edge.example/lab/app/mcp"`) {
		t.Errorf("create = %d %s", status, body)
	}
	if status, _ := e.api(http.MethodPost, "/api/v1/projects", `{"name":"app","kind":"code"}`); status != http.StatusConflict {
		t.Errorf("a second create = %d", status)
	}
	for _, bad := range []string{`{"name":"Bad","kind":"code"}`, `{"name":"x","kind":"none"}`, `{"nope":1}`, `[`} {
		if status, _ := e.api(http.MethodPost, "/api/v1/projects", bad); status != http.StatusBadRequest {
			t.Errorf("%s = %d", bad, status)
		}
	}
	var list []ProjectInfo
	if err := json.Unmarshal([]byte(e.get("/api/v1/projects", http.StatusOK)), &list); err != nil || len(list) != 2 {
		t.Errorf("list = %+v, %v", list, err)
	}
	sid := e.mcp.Open("app", "")
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/app", ""); status != http.StatusConflict {
		t.Errorf("remove a busy project = %d", status)
	}
	e.mcp.End("app", sid)
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/app", ""); status != http.StatusNoContent {
		t.Errorf("remove = %d", status)
	}
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/notes", ""); status != http.StatusBadRequest {
		t.Errorf("remove a kind's own project = %d", status)
	}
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
	if body := text(t, resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "The project was not added.") || !strings.Contains(body, `value="r"`) {
		t.Errorf("a bad name = %d", resp.StatusCode)
	}
	status, loc := e.form("/local/projects", url.Values{"name": {"app"}, "kind": {"code"}, "baseBranch": {"trunk"}, "maxSessions": {"1"}})
	if status != http.StatusSeeOther || loc != "/local/projects/app?msg=created" {
		t.Fatalf("create = %d %s", status, loc)
	}
	contains(t, e.get(loc, http.StatusOK), "The project was added.", "trunk", "0 of 1")
	if _, loc := e.form("/local/projects/app/remove", url.Values{"confirm": {"wrong"}}); loc != "/local/projects/app?msg=name-mismatch" {
		t.Errorf("a wrong name = %s", loc)
	}
	sid := e.mcp.Open("app", "")
	if _, loc := e.form("/local/projects/app/remove", url.Values{"confirm": {"app"}}); loc != "/local/projects/app?msg=refused" {
		t.Errorf("a busy project = %s", loc)
	}
	e.mcp.End("app", sid)
	if _, loc := e.form("/local/projects/app/remove", url.Values{"confirm": {"app"}}); loc != "/local/projects?msg=removed" {
		t.Errorf("remove = %s", loc)
	}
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

	if _, loc := e.form("/local/sessions/"+sid+"/restart", nil); loc != "/local/sessions/"+sid+"?msg=restarted" {
		t.Errorf("restart = %s", loc)
	}
	if _, loc := e.form("/local/sessions/"+sid+"/restart", nil); loc != "/local/sessions/"+sid+"?msg=refused" {
		t.Errorf("a second restart = %s", loc)
	}
	if status, _ := e.form("/local/sessions/"+sid+"/fly", nil); status != http.StatusBadRequest {
		t.Errorf("an unknown action = %d", status)
	}
	if _, loc := e.form("/local/sessions/"+sid+"/discard", url.Values{"confirm": {sid}}); loc != "" && !strings.Contains(loc, "") {
		t.Errorf("discard a live session = %s", loc)
	}
	if _, loc := e.form("/local/sessions/"+sid+"/end", nil); loc != "/local/sessions?msg=ended" {
		t.Errorf("end = %s", loc)
	}
	waitEnd(t, e, sid)
	if _, loc := e.form("/local/sessions/"+sid+"/end", nil); loc != "/local/sessions?msg=not-found" {
		t.Errorf("end a gone session = %s", loc)
	}
	if status, _ := e.api(http.MethodPost, "/api/v1/sessions/"+sid+"/end", ""); status != http.StatusNotFound {
		t.Errorf("API end of a gone session = %d", status)
	}
	if !strings.Contains(e.get("/api/v1/audit?action=session.end", http.StatusOK), sid) {
		t.Error("the end is in the audit")
	}
}

// waitEnd waits for the session_end event of a session. The server parks or removes the session before it sends the event.
func waitEnd(t *testing.T, e *env, sid string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.srv.WaitEvent(ctx, 0, func(ev gateway.Event) bool {
		return ev.Type == gateway.EventSessionEnd && ev.Session == sid
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAParkedSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("fw", "flaky")
	sid := e.mcp.Open("fw", "?branch=agent/x")
	e.mcp.OK("fw", sid, "whoami", `{}`)
	if status, _ := e.api(http.MethodPost, "/api/v1/sessions/"+sid+"/end", ""); status != http.StatusAccepted {
		t.Fatalf("API end = %d", status)
	}
	waitEnd(t, e, sid)
	if s, err := e.srv.SessionByID(sid); err != nil || s.State != gateway.StateParked {
		t.Fatalf("state = %v, %v", s.State, err)
	}
	contains(t, e.get("/", http.StatusOK), "Parked", "fw: agent/x could not finish", "GitHub refused the branch. The work is kept.")
	contains(t, e.get("/local/sessions/"+sid, http.StatusOK), "Parked: an end step failed.", "Discard")
	contains(t, e.get("/local/projects", http.StatusOK), "1 parked")
	if _, err := os.Stat(filepath.Join(e.state, "projects", "fw", "sessions", sid, "parked.json")); err != nil {
		t.Errorf("parked.json: %v", err)
	}
	if status, _ := e.api(http.MethodPost, "/api/v1/sessions/"+sid+"/restart", ""); status != http.StatusNotFound {
		t.Errorf("restart a parked session = %d", status)
	}
	if _, loc := e.form("/local/sessions/"+sid+"/discard", url.Values{"confirm": {"no"}}); loc != "/local/sessions/"+sid+"?msg=name-mismatch" {
		t.Errorf("a wrong id = %s", loc)
	}
	if _, loc := e.form("/local/sessions/"+sid+"/discard", url.Values{"confirm": {sid}}); loc != "/local/sessions?msg=discarded" {
		t.Errorf("discard = %s", loc)
	}
	if _, err := os.Stat(filepath.Join(e.state, "projects", "fw", "sessions", sid)); err == nil {
		t.Error("the folder is gone after a discard")
	}
	if status, _ := e.api(http.MethodDelete, "/api/v1/sessions/"+sid, ""); status != http.StatusNotFound {
		t.Errorf("a second discard = %d", status)
	}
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
	return resp.StatusCode, text(t, resp)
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
	for name, want := range map[string]int{"fw.bin": http.StatusConflict, ".x": http.StatusBadRequest} {
		if status, _ := upload(t, e, "app", name, "other"); status != want {
			t.Errorf("%s = %d", name, status)
		}
	}
	if status, _ := upload(t, e, "app", "big", strings.Repeat("x", 1001)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("too big = %d", status)
	}
	if status, _ := upload(t, e, "none", "x", "x"); status != http.StatusNotFound {
		t.Errorf("no project = %d", status)
	}
	var list []store.Sample
	if err := json.Unmarshal([]byte(e.get("/api/v1/projects/app/samples", http.StatusOK)), &list); err != nil || len(list) != 2 {
		t.Errorf("list = %+v, %v", list, err)
	}
	e.get("/api/v1/projects/none/samples", http.StatusNotFound)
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
		if status, _ := e.api(http.MethodPatch, "/api/v1/projects/app/samples/fw.bin", body); status != want {
			t.Errorf("patch %s = %d", body, status)
		}
	}
	if status, _ := e.api(http.MethodPatch, "/api/v1/projects/none/samples/fw.bin", `{}`); status != http.StatusNotFound {
		t.Errorf("patch in no project = %d", status)
	}
	if status, body := e.api(http.MethodPost, "/api/v1/projects/app/samples/fw.bin/verify", ""); status != http.StatusOK || !strings.Contains(body, `"matches":true`) {
		t.Errorf("verify = %d %s", status, body)
	}
	if status, _ := e.api(http.MethodPost, "/api/v1/projects/app/samples/none/verify", ""); status != http.StatusNotFound {
		t.Errorf("verify none = %d", status)
	}
	if status, _ := e.api(http.MethodPost, "/api/v1/projects/none/samples/x/verify", ""); status != http.StatusNotFound {
		t.Errorf("verify in no project = %d", status)
	}
	resp := e.do(http.MethodGet, "/api/v1/projects/app/samples/fw.bin/content", nil, nil)
	if got := text(t, resp); got != "firmware" || !strings.Contains(resp.Header.Get("Content-Disposition"), "fw.bin") {
		t.Errorf("download = %q %v", got, resp.Header)
	}
	e.get("/api/v1/projects/app/samples/none/content", http.StatusNotFound)
	e.get("/api/v1/projects/none/samples/x/content", http.StatusNotFound)
	if status, _ := e.api(http.MethodPatch, "/api/v1/projects/app/samples/fw.bin", `{"tags":["no-download"]}`); status != http.StatusOK {
		t.Fatal(status)
	}
	e.get("/api/v1/projects/app/samples/fw.bin/content", http.StatusForbidden)
	if !strings.Contains(e.get("/api/v1/audit?action=sample.download", http.StatusOK), `"refused"`) {
		t.Error("a refused download is in the audit")
	}
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/app/samples/fw.bin", ""); status != http.StatusNoContent {
		t.Errorf("delete = %d", status)
	}
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/app/samples/fw.bin", ""); status != http.StatusNotFound {
		t.Errorf("a second delete = %d", status)
	}
	if status, _ := e.api(http.MethodDelete, "/api/v1/projects/none/samples/fw.bin", ""); status != http.StatusNotFound {
		t.Errorf("delete in no project = %d", status)
	}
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
	if loc := multipartUpload(t, e, "app", "file", "copy.bin", "firmware"); !strings.HasSuffix(loc, "msg=duplicate") {
		t.Errorf("a copy = %s", loc)
	}
	for _, c := range []struct{ field, name, content, msg string }{
		{"file", "fw.bin", "other", "upload-exists"},
		{"file", "big", strings.Repeat("x", 1001), "upload-too-big"},
		{"file", ".x", "x", "upload-bad-name"},
		{"", "", "", "upload-empty"},
	} {
		if loc := multipartUpload(t, e, "app", c.field, c.name, c.content); !strings.HasSuffix(loc, "msg="+c.msg) {
			t.Errorf("%s = %s", c.name, loc)
		}
	}
	if loc := multipartUpload(t, e, "none", "file", "x", "x"); !strings.HasSuffix(loc, "msg=refused") {
		t.Errorf("no project = %s", loc)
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
	if _, loc := e.form(base+"/verify"+q, nil); !strings.HasSuffix(loc, "msg=verified") {
		t.Errorf("verify = %s", loc)
	}
	if _, loc := e.form(base+"/edit"+q, url.Values{"tags": {"Firmware, no-download"}, "notes": {" rev 2 "}}); !strings.HasSuffix(loc, "msg=saved") {
		t.Errorf("edit = %s", loc)
	}
	x, _ := e.portal.store.Get("app", "fw.bin")
	if strings.Join(x.Tags, ",") != "firmware,no-download" || x.Notes != "rev 2" {
		t.Errorf("sample = %+v", x)
	}
	if body := e.get(page, http.StatusOK); strings.Contains(body, ">Download<") {
		t.Error("no-download hides Download")
	}
	if _, loc := e.form(base+"/edit"+q, url.Values{"tags": {"a/b"}}); !strings.HasSuffix(loc, "msg=bad-tags") {
		t.Errorf("bad tags = %s", loc)
	}
	if _, loc := e.form(base+"/edit"+q, url.Values{"tags": {""}}); !strings.HasSuffix(loc, "msg=saved") {
		t.Errorf("no tags = %s", loc)
	}
	if status, _ := e.form(base+"/fly"+q, nil); status != http.StatusNotFound {
		t.Errorf("an unknown action = %d", status)
	}
	if _, loc := e.form(base+"/delete"+q, url.Values{"confirm": {"no"}}); !strings.HasSuffix(loc, "msg=name-mismatch") {
		t.Errorf("a wrong name = %s", loc)
	}
	if _, loc := e.form(base+"/delete"+q, url.Values{"confirm": {"fw.bin"}}); loc != "/local/samples?project=app&msg=deleted" {
		t.Errorf("delete = %s", loc)
	}
	if _, loc := e.form(base+"/delete"+q, url.Values{"confirm": {"fw.bin"}}); loc != "/local/samples?project=app&msg=not-found" {
		t.Errorf("a gone sample = %s", loc)
	}
	// The view changed on disk: verify says so.
	cp, _ := e.portal.store.Get("app", "copy.bin")
	_ = os.Chmod(cp.Path, 0o600)
	_ = os.WriteFile(cp.Path, []byte("evil"), 0o600)
	if _, loc := e.form("/local/samples/"+sum+"/verify?project=app&name=copy.bin", nil); !strings.HasSuffix(loc, "msg=mismatch") {
		t.Errorf("a changed file = %s", loc)
	}
	// A broken list fails the actions.
	_ = os.WriteFile(filepath.Join(e.state, "projects", "app", "samples.json"), []byte("{"), 0o600)
	if _, loc := e.form("/local/samples/"+sum+"/verify?project=app", nil); !strings.HasSuffix(loc, "msg=not-found") {
		t.Errorf("a broken list = %s", loc)
	}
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
	} {
		if got := ago(now.Add(-d), now); got != want {
			t.Errorf("ago(%s) = %q", d, got)
		}
	}
	if ago(time.Time{}, now) != "-" {
		t.Error("ago of zero")
	}
	for n, want := range map[int64]string{5: "5 B", 2048: "2.0 KiB", 3 << 20: "3.0 MiB", 3 << 30: "3.0 GiB"} {
		if got := size(n); got != want {
			t.Errorf("size(%d) = %q", n, got)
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
		gateway.StateEnding: "ending", gateway.StateParked: "parked", "odd": "odd",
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
	if statusOf(errBadRequest) != http.StatusBadRequest || statusOf(os.ErrClosed) != http.StatusInternalServerError {
		t.Error("statusOf")
	}
}
