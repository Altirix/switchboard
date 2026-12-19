package portal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"

	storecap "github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, testcmd.Commands{"render": fakeRender}, runnertest.Commands)
	testmcp.MainIfChild()
	workspace.SyncWait = 10 * time.Millisecond
	os.Exit(m.Run())
}

// fakeRender is the renderer of these tests: render SRC OUT copies the *.svg files of SRC to OUT.
func fakeRender(args []string) int {
	src, out := args[0], args[1]
	names, err := filepath.Glob(filepath.Join(src, "*.svg"))
	for _, name := range names {
		var b []byte
		if b, err = os.ReadFile(name); err == nil { //nolint:gosec // G304: a file of the test's work tree.
			err = os.WriteFile(filepath.Join(out, filepath.Base(name)), b, 0o600) //nolint:gosec // G703: the test's own folder.
		}
		if err != nil {
			break
		}
	}
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		return 1
	}
	return 0
}

type env struct {
	t      *testing.T
	cfg    gateway.Config
	srv    *gateway.Server
	portal *Portal
	web    *httptest.Server
	mcp    *mcptest.Client
	state  string
	user   string
}

// failingRelay parks every session of its kind: its end step fails.
type failingRelay struct{}

func (failingRelay) Name() string { return "relay" }
func (failingRelay) End(context.Context, *gateway.Session, string) error {
	return errors.New("GitHub refused the branch")
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, nil)
}

// newEnvWith is newEnv with a change to the portal's config, such as a hub or peers.
func newEnvWith(t *testing.T, edit func(*gateway.PortalListener)) *env {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("a-secret-of-thirty-two-characters"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	builder, err := json.Marshal(map[string]any{
		"command": testcmd.Command(t, "write", "{out}/a", "{name}\n"), "version": "v1", "onUpload": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := json.Marshal(map[string]any{
		"type": "render", "command": testcmd.Command(t, "render", "{src}", "{out}"),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := `"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"`
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",
		"relay":{"listen":"y","secretFile":"` + secret + `"},
		"portal":{"listen":"z","trustedProxies":["127.0.0.1","::1/128"],"mcpBase":"https://edge.example/lab/","signOutURL":"https://sso.example/out"},
		"samples":{"maxFile":1000,"quota":5000},
		"kinds":{
			"code":{"capabilities":["workspace","store"],"projects":true,"maxSessions":2,"endpoints":{"cli":{"tools":{"allow":["whoami"]}}},` + server + `},
			"flaky":{"capabilities":["workspace","relay"],"workspace":"git","projects":true,` + server + `},
			"eda":{"capabilities":["workspace","store","units"],"workspace":"git","projects":true,
				"units":{"samples":{"paths":["notes/{sha8}/"]}},` + server + `},
			"re":{"capabilities":["store","cache"],"projects":true,"cache":` + string(builder) + `,` + server + `},
			"iface":{"capabilities":["workspace","units","shared"],"workspace":"git","projects":true,"shared":{"units":["iface:*"]},` + server + `},
			"rec":{"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
				"records":{"tools":[{"tool":"echo","record":"name","addr":"address","value":"name"}]},` + server + `},
			"cad":{"capabilities":["workspace","view"],"workspace":"git","projects":true,"view":` + string(renderer) + `,` + server + `},
			"browser":{"capabilities":["view"],"view":{"type":"vnc","url":"https://edge.example/novnc/vnc.html?path=browser"},` + server + `},
			"notes":{` + server + `}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(cfg.Portal)
	}
	srv, err := gateway.New(cfg, gateway.Options{Capabilities: map[string]gateway.Factory{
		workspace.Name: workspace.New, storecap.Name: storecap.New, unitscap.Name: unitscap.New, cachecap.Name: cachecap.New, sharedcap.Name: sharedcap.New,
		recordscap.Name: recordscap.New,
		"relay":         func(gateway.CapabilityEnv) (gateway.Capability, error) { return failingRelay{}, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := New(t.Context(), srv, cfg, storecap.Open(&cfg), Options{Heartbeat: 50 * time.Millisecond, Units: unitscap.Open(&cfg, srv.State()), Cache: cachecap.Open(&cfg, nil), Changes: sharedcap.OpenBook(&cfg, srv.State()), Records: recordscap.OpenBook(&cfg, srv.State())})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(p)
	mcpSrv := httptest.NewServer(srv)
	t.Cleanup(func() {
		web.Close()
		mcpSrv.Close()
		srv.Shutdown()
		// A render that a test started still writes in the state folder, which the test is about to delete.
		if p.renders != nil {
			p.renders.Wait()
		}
	})
	return &env{t: t, cfg: cfg, srv: srv, portal: p, web: web, mcp: &mcptest.Client{T: t, Base: mcpSrv.URL, HTTP: gatewaytest.Client(mcpSrv.Client())}, state: state, user: "owner"}
}

// newBareEnv makes a portal with no capabilities, for the kinds of kindsJSON, such as {"notes":{...}}. Its kinds
// need no server that runs.
func newBareEnv(t *testing.T, kindsJSON string) *env {
	t.Helper()
	return newBareEnvWith(t, "", kindsJSON)
}

// newBareEnvWith is newBareEnv with more of the gateway's config, such as `"runner":{...},`.
func newBareEnvWith(t *testing.T, more, kindsJSON string) *env {
	t.Helper()
	return newBareEnvIn(t, t.TempDir(), more, kindsJSON)
}

// newBareEnvIn is newBareEnvWith in the state folder state.
func newBareEnvIn(t *testing.T, state, more, kindsJSON string) *env {
	t.Helper()
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `",` + more + `
		"portal":{"listen":"z","trustedProxies":["127.0.0.1","::1/128"]},"kinds":` + kindsJSON + `}`))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.New(cfg, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(t.Context(), srv, cfg, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(p)
	t.Cleanup(func() {
		web.Close()
		srv.Shutdown()
	})
	return &env{t: t, cfg: cfg, srv: srv, portal: p, web: web, state: state, user: "owner"}
}

// reply is a read response.
type reply struct {
	StatusCode int
	Header     http.Header
	Body       string
}

// do sends a request as the signed-in owner and reads the response. It does not follow redirects.
func (e *env) do(method, path string, body io.Reader, header map[string]string) reply {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, e.web.URL+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if e.user != "" {
		req.Header.Set(HeaderUser, e.user)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	c := *e.web.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return reply{StatusCode: resp.StatusCode, Header: resp.Header, Body: string(b)}
}

// get fetches a page and checks its status.
func (e *env) get(path string, status int) string {
	e.t.Helper()
	resp := e.do(http.MethodGet, path, nil, nil)
	if resp.StatusCode != status {
		e.t.Fatalf("GET %s = %d, want %d\n%s", path, resp.StatusCode, status, resp.Body)
	}
	return resp.Body
}

// api sends a change through the API, with the portal's header.
func (e *env) api(method, path, body string) (int, string) {
	e.t.Helper()
	resp := e.do(method, path, strings.NewReader(body), map[string]string{HeaderRequest: "1", "Content-Type": "application/json"})
	return resp.StatusCode, resp.Body
}

// apiTo sends a change through the API and checks its status.
func (e *env) apiTo(status int, method, path, body string) bool {
	e.t.Helper()
	got, reply := e.api(method, path, body)
	if got != status {
		e.t.Errorf("%s %s = %d, want %d\n%s", method, path, got, status, reply)
	}
	return got == status
}

// form posts a page form with the owner's token. It gives the status and the Location.
func (e *env) form(path string, values url.Values) (int, string) {
	e.t.Helper()
	if values == nil {
		values = url.Values{}
	}
	values.Set("csrf", e.portal.token(e.user))
	resp := e.do(http.MethodPost, path, strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": e.web.URL})
	return resp.StatusCode, resp.Header.Get("Location")
}

// formTo posts a page form and checks its Location. A want of "msg=..." checks only the end.
func (e *env) formTo(want, path string, values url.Values) {
	e.t.Helper()
	_, loc := e.form(path, values)
	if loc != want && (!strings.HasPrefix(want, "msg=") || !strings.HasSuffix(loc, want)) {
		e.t.Errorf("POST %s = %s, want %s", path, loc, want)
	}
}

func (e *env) addProject(name, kind string) {
	e.t.Helper()
	if _, err := e.srv.AddProject(e.t.Context(), gateway.Project{Name: name, Kind: kind}); err != nil {
		e.t.Fatal(err)
	}
}

func contains(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("the page does not hold %q", w)
		}
	}
}
