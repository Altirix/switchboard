package cache_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/build"
	"github.com/Altirix/switchboard/internal/cap/cache"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gateway/gatewaytest"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, builders)
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

func TestTools(t *testing.T) {
	t.Parallel()
	e := newEnv(t, good(t), "")
	e.cfg.Kinds["re"] = func(k gateway.Kind) gateway.Kind {
		k.Server.Command = []string{os.Args[0]}
		k.Server.Env = map[string]string{testmcp.EnvVar: testmcp.ModeServe}
		return k
	}(e.cfg.Kinds["re"])
	srv, err := gateway.New(*e.cfg, gateway.Options{Capabilities: map[string]gateway.Factory{storecap.Name: storecap.New(e.samples), cache.Name: cache.New(e.m)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddProject(t.Context(), e.p); err != nil {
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
	c := &mcptest.Client{T: t, Base: ts.URL, HTTP: gatewaytest.Client(ts.Client())}
	sid := c.Open("app", "")
	lookup := func() cache.Entry {
		var got cache.Entry
		if err := json.Unmarshal([]byte(c.OK("app", sid, "cache_lookup", `{"sample":"fw.bin"}`)), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := lookup(); got.State != build.StateNone {
		t.Fatalf("lookup = %+v", got)
	}
	if out := c.OK("app", sid, "cache_build", `{"sample":"fw.bin"}`); !strings.Contains(out, "building") {
		t.Errorf("build = %s", out)
	}
	e.m.Wait()
	if got := lookup(); got.State != build.StateReady {
		t.Fatalf("lookup = %+v", got)
	}
	if out := c.OK("app", sid, "cache_build", `{"sample":"fw.bin"}`); !strings.Contains(out, "is ready at /") {
		t.Errorf("build = %s", out)
	}
	for _, bad := range []struct{ tool, args, want string }{
		{"cache_lookup", `{"sample":"none.bin"}`, "no sample none.bin"},
		{"cache_build", `{"sample":"none.bin"}`, "no sample none.bin"},
		{"cache_lookup", `{}`, "sample is empty"},
		{"cache_build", `{"x":1}`, "arguments"},
		{"cache_build", `{"sample":"../fw.bin"}`, "not a sample name"},
	} {
		if out, isErr := c.Call("app", sid, bad.tool, bad.args); !isErr || !strings.Contains(out, bad.want) {
			t.Errorf("%s %s = %s", bad.tool, bad.args, out)
		}
	}
}
