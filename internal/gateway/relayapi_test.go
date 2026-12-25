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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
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
		// The readiness tests need a free space that any test disk has.
		c.MinFreeSpace = 1 << 20
		o.Capabilities = map[string]Factory{
			"workspace": func(CapabilityEnv) (Capability, error) { return &fakeCap{}, nil },
			"relay":     func(CapabilityEnv) (Capability, error) { return &fakeCap{}, nil },
		}
		o.Relay = &fakeBook{}
	})
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/app.git", Protected: []string{"release"}})
	api, err := e.srv.NewRelayAPI()
	must(t, err)
	api.Poll = 50 * time.Millisecond
	ts := httptest.NewServer(api)
	t.Cleanup(ts.Close)
	return e, ts
}

// fakeBook keeps the reports that it gets. It refuses the types that are not reports of the relay's state.
type fakeBook struct {
	mu   sync.Mutex
	kept []relayapi.Report
}

func (b *fakeBook) Apply(_ *state.Tx, rep relayapi.Report, _ time.Time) error {
	switch rep.Type {
	case relayapi.ReportSynced, relayapi.ReportPushed, relayapi.ReportRefused, relayapi.ReportDeployKey,
		relayapi.ReportAccessChecked, relayapi.ReportRotationFailed:
	default:
		return errors.New("unknown type")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.kept = append(b.kept, rep)
	return nil
}

func (b *fakeBook) reports() []relayapi.Report {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.kept)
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
	e, ts := relayEnv(t)
	status, body := relayDo(t, ts, http.MethodGet, "/v1/projects", "", testSecret)
	id := e.srv.project("app").ID
	if status != http.StatusOK || strings.TrimSpace(body) != `[{"id":"`+id+`","name":"app","repo":"git@example.com:o/app.git","baseBranch":"main","protected":["main","release"]}]` {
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

func TestRelayAPICommands(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	for _, after := range []string{"", "x", "-1"} {
		if status, _ := relayDo(t, ts, http.MethodGet, "/v1/commands?after="+after, "", testSecret); status != http.StatusBadRequest {
			t.Errorf("after %q: %d", after, status)
		}
	}
	// Adding the project asked for a sync.
	var c relayapi.Commands
	_, body := relayDo(t, ts, http.MethodGet, "/v1/commands?after=0", "", testSecret)
	must(t, json.Unmarshal([]byte(body), &c))
	if len(c.Commands) != 1 || c.Commands[0] != (relayapi.Command{ID: 1, Type: relayapi.CommandSync, Project: "app"}) {
		t.Fatalf("commands = %s", body)
	}
	// Nothing new: the poll ends empty.
	_, body = relayDo(t, ts, http.MethodGet, "/v1/commands?after=1", "", testSecret)
	if err := json.Unmarshal([]byte(body), &c); err != nil || c.Commands == nil || len(c.Commands) != 0 {
		t.Errorf("empty poll = %s, %v", body, err)
	}
	// The report that answers the command removes it from the outbox.
	must(t, e.srv.Report(t.Context(), relayapi.Report{Type: relayapi.ReportSynced, Project: "app", Commit: "abc", Command: 1}))
	if got := commandsOf(t, e, relayapi.CommandSync); len(got) != 0 {
		t.Errorf("after the answer the outbox holds %+v", got)
	}
}

// A store that cannot be read fails the poll, so that the relay asks again from the start.
func TestRelayAPICommandsWithABrokenStore(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	brokenStore(t, e)

	if status, body := relayDo(t, ts, http.MethodGet, "/v1/commands?after=0", "", testSecret); status != http.StatusInternalServerError {
		t.Errorf("poll = %d %s", status, body)
	}
}

// A new commit of a session branch asks the relay to push it, and the report goes to the relay's book.
func TestABranchUpdateAsksForAPushAndTheReportIsKept(t *testing.T) {
	t.Parallel()
	e, _ := relayEnv(t)
	app := *e
	app.url = e.http.URL + "/app/mcp"
	sess := e.srv.session(app.open())

	sess.Emit(Event{Type: EventBranchUpdated, Branch: "agent/x", Commit: "c1"})
	must(t, e.srv.Report(t.Context(), relayapi.Report{Type: relayapi.ReportRefused, Project: "app", Branch: "agent/x", Commit: "c1", Detail: "no"}))

	cmds := commandsOf(t, e, relayapi.CommandPush)
	got := e.srv.opt.Relay.(*fakeBook).reports()
	if len(cmds) != 1 || cmds[0].Branch != "agent/x" || len(got) != 1 || got[0].Branch != "agent/x" || got[0].Detail != "no" {
		t.Errorf("commands %+v; reports %+v", cmds, got)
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
		`{"type":"synced","project":"app","commit":"abc","command":7}`: http.StatusNoContent,
		`{"type":"done","project":"app","command":1}`:                  http.StatusNoContent,
		`{"type":"push_refused","project":"app","branch":"agent/x","commit":"c","detail":"` + strings.Repeat("d", 5000) + `"}`: http.StatusNoContent,
		`{"type":"branch_pushed","project":"app","branch":"agent/x","commit":"c"}`:                                             http.StatusNoContent,
	} {
		if status, out := relayDo(t, ts, http.MethodPost, "/v1/reports", body, testSecret); status != want {
			t.Errorf("%.60s: %d %s", body, status, out)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	refused, err := e.srv.WaitEvent(ctx, 0, func(ev Event) bool { return ev.Type == relayapi.ReportRefused })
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
	if e.srv.LastEvent() != 2 {
		t.Errorf("last %d", e.srv.LastEvent())
	}
}
