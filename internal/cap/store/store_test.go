package store_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/mcptest"
	storelib "github.com/Altirix/switchboard/internal/store"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testmcp.MainIfChild()
	workspace.SyncWait = 10 * time.Millisecond
	os.Exit(m.Run())
}

type env struct {
	cfg   gateway.Config
	srv   *gateway.Server
	mcp   *mcptest.Client
	state string
	st    *storelib.Store
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("a-secret-of-thirty-two-characters"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	cfg, err := gateway.ParseConfig([]byte(`{"listen":"x","stateDir":"` + state + `","relay":{"listen":"y","secretFile":"` + secret + `"},
		"samples":{"maxFile":100,"quota":1000},
		"kinds":{"code":{"capabilities":["store","relay","workspace"],"workspace":"git","projects":true,
			"server":{"command":["` + os.Args[0] + `"],"env":{"` + testmcp.EnvVar + `":"serve"}},"stopGrace":"5s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewStore(&cfg, nil)
	srv, err := gateway.New(cfg, gateway.Options{State: gatewaytest.State(t, state), Capabilities: map[string]gateway.Factory{
		workspace.Name: workspace.New, store.Name: store.New(st), "relay": func(gateway.CapabilityEnv) (gateway.Capability, error) { return relayStub{}, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "code"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	for name, content := range map[string]string{"fw.bin": "firmware", "boot.bin": "boot"} {
		if _, _, err := st.Put("app", name, "owner", strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Update("app", "fw.bin", []string{"firmware"}, nil); err != nil {
		t.Fatal(err)
	}
	return &env{cfg: cfg, srv: srv, mcp: &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}, state: state, st: st}
}

func (e *env) samples() string { return filepath.Join(e.state, "projects", "app", "samples") }

func (e *env) breakList(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.state, "projects", "app", "samples.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
}

type relayStub struct{}

func (relayStub) Name() string { return "relay" }

func TestLimitsFromTheConfig(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if st := e.st; st.MaxFile != 100 || st.Quota != 1000 {
		t.Errorf("limits = %d, %d", st.MaxFile, st.Quota)
	}
}

func TestSamplesList(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.mcp.Open("app", "")
	var got struct {
		Samples []map[string]any `json:"samples"`
	}
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "samples_list", `{}`)), &got); err != nil || len(got.Samples) != 2 {
		t.Fatalf("samples_list = %+v, %v", got, err)
	}
	if got.Samples[1]["path"] != filepath.Join(e.samples(), "fw.bin") || got.Samples[1]["uploadedBy"] != nil {
		t.Errorf("a sample = %v", got.Samples[1])
	}
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "samples_list", `{"tag":"FIRMWARE"}`)), &got); err != nil || len(got.Samples) != 1 {
		t.Errorf("by tag = %+v, %v", got, err)
	}
	if _, isErr := e.mcp.Call("app", sid, "samples_list", `{"tag":1}`); !isErr {
		t.Error("bad arguments must fail")
	}
	if status := e.mcp.Status("app", sid, "store"); status["samples"] != float64(2) || status["folder"] != e.samples() {
		t.Errorf("status = %v", status)
	}
	var who testmcp.Whoami
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "whoami", `{}`)), &who); err != nil || who.Env["SWITCHBOARD_SAMPLES"] != e.samples() {
		t.Errorf("whoami = %+v, %v", who, err)
	}
	e.breakList(t)
	if _, isErr := e.mcp.Call("app", sid, "samples_list", `{}`); !isErr {
		t.Error("samples_list with a broken list must fail")
	}
	if status := e.mcp.Status("app", sid, "store"); status["error"] == nil {
		t.Errorf("status = %v", status)
	}
}

func TestThePolicyHasTheHashes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	api, err := e.srv.NewRelayAPI()
	if err != nil {
		t.Fatal(err)
	}
	policy := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/v1/policy?project=app&branch=agent/x", nil)
		req.Header.Set("Authorization", "Bearer a-secret-of-thirty-two-characters")
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec
	}
	var pol gate.Policy
	if err := json.NewDecoder(policy().Body).Decode(&pol); err != nil || len(pol.SampleHashes) != 2 {
		t.Errorf("policy = %+v, %v", pol, err)
	}
	e.breakList(t)
	if rec := policy(); rec.Code != http.StatusInternalServerError {
		t.Errorf("policy with a broken list = %d %s", rec.Code, rec.Body)
	}
}

func TestNoLimitsKeepTheDefaults(t *testing.T) {
	t.Parallel()
	cfg := gateway.Config{StateDir: t.TempDir()}
	st := store.NewStore(&cfg, nil)
	if st.MaxFile != 1<<30 || st.Quota != 50<<30 {
		t.Errorf("limits = %d, %d", st.MaxFile, st.Quota)
	}
}
