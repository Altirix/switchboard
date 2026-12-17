package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/sshkey"
)

const testSecret = "a-secret-of-thirty-two-characters"

// relayEnv has the kind "code", which uses the relay, and the kind "p", which does not. The project "app" is of kind
// code.
func relayEnv(t *testing.T) (*env, *httptest.Server) {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "secret")
	writeFile(t, secret, testSecret+"\n")
	e := newEnv(t, func(c *Config, o *Options) {
		k := c.Kinds["p"]
		k.Projects, k.Capabilities, k.Workspace = true, []string{"workspace", "relay"}, "git"
		c.Kinds["code"] = k
		c.Relay = &RelayListener{Listen: "x", SecretFile: secret}
		o.Capabilities = map[string]Factory{
			"workspace": func(CapabilityEnv) (Capability, error) { return &fakeCap{}, nil },
			"relay":     func(CapabilityEnv) (Capability, error) { return &fakeCap{}, nil },
		}
	})
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/app.git", Protected: []string{"release"}})
	api, err := e.srv.NewRelayAPI()
	must(t, err)
	api.Poll = 50 * time.Millisecond
	ts := httptest.NewServer(api)
	t.Cleanup(ts.Close)
	return e, ts
}

func relayDo(t *testing.T, ts *httptest.Server, method, path, body, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, ts.URL+path, strings.NewReader(body))
	must(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := ts.Client().Do(req)
	must(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRelayAPIAuth(t *testing.T) {
	t.Parallel()
	_, ts := relayEnv(t)
	for _, token := range []string{"", "wrong", testSecret + "x"} {
		if status, _ := relayDo(t, ts, http.MethodGet, "/v1/projects", "", token); status != http.StatusUnauthorized {
			t.Errorf("token %q: status %d", token, status)
		}
	}
	if status, _ := relayDo(t, ts, http.MethodGet, "/v1/nothing", "", testSecret); status != http.StatusNotFound {
		t.Errorf("unknown path: %d", status)
	}
	if status, _ := relayDo(t, ts, http.MethodPost, "/v1/projects", "", testSecret); status != http.StatusNotFound {
		t.Errorf("wrong method: %d", status)
	}
}

func TestRelayAPIProjectsAndPolicy(t *testing.T) {
	t.Parallel()
	_, ts := relayEnv(t)
	status, body := relayDo(t, ts, http.MethodGet, "/v1/projects", "", testSecret)
	if status != http.StatusOK || strings.TrimSpace(body) != `[{"name":"app","repo":"git@example.com:o/app.git","baseBranch":"main","protected":["main","release"]}]` {
		t.Errorf("projects: %d %s", status, body)
	}
	status, body = relayDo(t, ts, http.MethodGet, "/v1/policy?project=app&branch=agent/x", "", testSecret)
	if status != http.StatusOK || strings.TrimSpace(body) != `{"protected":["main","release"],"allowedBranch":"agent/x","allPaths":true}` {
		t.Errorf("policy: %d %s", status, body)
	}
	for path, want := range map[string]int{
		"/v1/policy?project=app&branch=main":        http.StatusForbidden,
		"/v1/policy?project=app&branch=feature":     http.StatusForbidden,
		"/v1/policy?project=app&branch=agent/a..b":  http.StatusForbidden,
		"/v1/policy?project=p&branch=agent/x":       http.StatusNotFound,
		"/v1/policy?project=nothing&branch=agent/x": http.StatusNotFound,
	} {
		if status, body := relayDo(t, ts, http.MethodGet, path, "", testSecret); status != want {
			t.Errorf("%s: %d %s", path, status, body)
		}
	}
}

func TestRelayAPIEvents(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	for _, since := range []string{"", "x", "-1"} {
		if status, _ := relayDo(t, ts, http.MethodGet, "/v1/events?since="+since, "", testSecret); status != http.StatusBadRequest {
			t.Errorf("since %q: %d", since, status)
		}
	}
	var ev Events
	_, body := relayDo(t, ts, http.MethodGet, "/v1/events?since=0", "", testSecret)
	must(t, json.Unmarshal([]byte(body), &ev))
	if ev.Epoch != e.srv.Epoch() || len(ev.Events) != 1 || ev.Events[0].Type != EventProjectAdded || ev.Last != 1 {
		t.Errorf("events = %+v", ev)
	}
	// Nothing new: the poll ends empty, with the same last number.
	_, body = relayDo(t, ts, http.MethodGet, "/v1/events?since=1", "", testSecret)
	if err := json.Unmarshal([]byte(body), &ev); err != nil || len(ev.Events) != 0 || ev.Events == nil || ev.Last != 1 {
		t.Errorf("empty poll = %s, %v", body, err)
	}
}

func TestRelayAPIReports(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	for body, want := range map[string]int{
		`{`: http.StatusBadRequest,
		`{"type":"synced","project":"app","extra":1}`:                  http.StatusBadRequest,
		`{"type":"nonsense","project":"app"}`:                          http.StatusBadRequest,
		`{"type":"branch_updated","project":"app"}`:                    http.StatusBadRequest,
		`{"type":"synced","project":"p"}`:                              http.StatusNotFound,
		`{"type":"synced","project":"app","commit":"abc","answers":7}`: http.StatusNoContent,
		`{"type":"push_refused","project":"app","branch":"agent/x","commit":"c","detail":"` + strings.Repeat("d", 5000) + `"}`: http.StatusNoContent,
		`{"type":"branch_pushed","project":"app","branch":"agent/x","commit":"c"}`:                                             http.StatusNoContent,
	} {
		if status, out := relayDo(t, ts, http.MethodPost, "/v1/reports", body, testSecret); status != want {
			t.Errorf("%.60s: %d %s", body, status, out)
		}
	}
	// The deploy key and the access check.
	_, pub, err := sshkey.Generate("c")
	must(t, err)
	for body, want := range map[string]int{
		`{"type":"deploy_key","project":"app","detail":"ssh-rsa AAAA"}`:          http.StatusBadRequest,
		`{"type":"deploy_key","project":"app","detail":"` + pub + `"}`:           http.StatusNoContent,
		`{"type":"deploy_key","project":"app","detail":"` + pub + `"}` + "\n":    http.StatusNoContent,
		`{"type":"access_checked","project":"app","detail":"maybe","answers":1}`: http.StatusBadRequest,
		`{"type":"access_checked","project":"app","detail":"ok","answers":99}`:   http.StatusNoContent,
	} {
		if status, out := relayDo(t, ts, http.MethodPost, "/v1/reports", body, testSecret); status != want {
			t.Errorf("%.60s: %d %s", body, status, out)
		}
	}
	k, err := e.srv.DeployKey("app")
	if fp, _ := sshkey.Fingerprint(pub); err != nil || k.PublicKey != pub || k.Fingerprint != fp || k.Check != nil {
		t.Fatalf("key = %+v, %v", k, err)
	}
	k, err = e.srv.RequestAccessCheck("app")
	must(t, err)
	seq := strconv.FormatInt(k.Check.Seq, 10)
	for _, detail := range []string{"ok", "read_only: no write"} {
		// An answer to another check changes nothing; the answer to this one does.
		relayDo(t, ts, http.MethodPost, "/v1/reports", `{"type":"access_checked","project":"app","detail":"`+detail+`","answers":`+seq+`1}`, testSecret)
		relayDo(t, ts, http.MethodPost, "/v1/reports", `{"type":"access_checked","project":"app","detail":"`+detail+`","answers":`+seq+`}`, testSecret)
	}
	if k, _ = e.srv.DeployKey("app"); k.Check.Result != AccessReadOnly || k.Check.Detail != "no write" || k.Check.Done.IsZero() {
		t.Errorf("check = %+v", k.Check)
	}
	// A new key clears the check.
	_, pub2, err := sshkey.Generate("c")
	must(t, err)
	must(t, e.srv.setDeployKey("app", pub2))
	if k, _ = e.srv.DeployKey("app"); k.Check != nil || k.PublicKey != pub2 {
		t.Errorf("new key = %+v", k)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	refused, err := e.srv.WaitEvent(ctx, 0, func(ev Event) bool { return ev.Type == EventPushRefused })
	if err != nil || len(refused.Detail) != 4000 || refused.Branch != "agent/x" || refused.Project != "app" {
		t.Errorf("refused event = %+v, %v", refused, err)
	}
	synced, err := e.srv.WaitEvent(ctx, 0, func(ev Event) bool { return ev.Type == EventSynced })
	if err != nil || synced.Answers != 7 || synced.Commit != "abc" {
		t.Errorf("synced event = %+v, %v", synced, err)
	}
}

func TestRelayAPIGitRoutes(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	for _, path := range []string{"/v1/git/p/cache.git/info/refs", "/v1/git/app/other.git/info/refs", "/v1/git/app/cache.git/../x", "/v1/git/nothing/cache.git/info/refs"} {
		if status, _ := relayDo(t, ts, http.MethodGet, path, "", testSecret); status != http.StatusNotFound {
			t.Errorf("%s: %d", path, status)
		}
	}
	status, body := relayDo(t, ts, http.MethodGet, "/v1/git/app/cache.git/info/refs?service=git-upload-pack", "", testSecret)
	if status != http.StatusOK || !strings.Contains(body, "git-upload-pack") {
		t.Errorf("info/refs: %d %.200s", status, body)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.StateDir, "projects", "app", "cache.git", "HEAD")); err != nil {
		t.Errorf("the git endpoint must make the cache: %v", err)
	}
	// A cache that cannot be made: a file is in its place.
	e.addProject(Project{Name: "app2", Kind: "code"})
	must(t, os.MkdirAll(filepath.Join(e.cfg.StateDir, "projects", "app2"), 0o700))
	writeFile(t, filepath.Join(e.cfg.StateDir, "projects", "app2", "cache.git"), "")
	if status, _ := relayDo(t, ts, http.MethodGet, "/v1/git/app2/cache.git/info/refs?service=git-upload-pack", "", testSecret); status != http.StatusInternalServerError {
		t.Errorf("a cache that cannot be made: %d", status)
	}
}

func TestNewRelayAPIErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, body := range map[string]string{"short": "tiny\n", "good": testSecret, "sixteen": "0123456789abcdef\n"} {
		writeFile(t, filepath.Join(dir, name), body)
	}
	api, err := mustNew(t, Config{Relay: &RelayListener{SecretFile: filepath.Join(dir, "sixteen")}}, Options{}).NewRelayAPI()
	if err != nil || api.Poll != 25*time.Second {
		t.Errorf("a secret of 16 characters: %+v, %v", api, err)
	}
	for name, cfg := range map[string]Config{
		"no listener": {},
		"no file":     {Relay: &RelayListener{SecretFile: filepath.Join(dir, "missing")}},
		"short":       {Relay: &RelayListener{SecretFile: filepath.Join(dir, "short")}},
		"no git":      {Relay: &RelayListener{SecretFile: filepath.Join(dir, "good")}, Git: "/nonexistent/git"},
	} {
		if _, err := mustNew(t, cfg, Options{}).NewRelayAPI(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestWaitEvent(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.srv.Emit(Event{Type: "a"})
	e.srv.Emit(Event{Type: "b"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if ev, err := e.srv.WaitEvent(ctx, 0, func(ev Event) bool { return ev.Type == "b" }); err != nil || ev.Seq != 2 {
		t.Errorf("WaitEvent b = %+v, %v", ev, err)
	}
	if _, err := e.srv.WaitEvent(ctx, 0, func(ev Event) bool { return ev.Type == "c" }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WaitEvent c = %v", err)
	}
	if _, err := e.srv.WaitEvent(context.Background(), 99, func(Event) bool { return true }); err == nil {
		t.Error("an event number from the future must fail")
	}
	// The next event number is from the future too: no wait.
	start := time.Now()
	long, cancelLong := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelLong()
	if got := e.srv.EventsSince(long, 3); got != nil || time.Since(start) > 2*time.Second {
		t.Errorf("EventsSince(3) = %+v after %s", got, time.Since(start))
	}
	if e.srv.LastEvent() != 2 || e.srv.Epoch() == "" {
		t.Errorf("last %d, epoch %q", e.srv.LastEvent(), e.srv.Epoch())
	}
}
