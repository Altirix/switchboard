package gateway

import (
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/child"
)

func TestMeter(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	e.tool(sid, "whoami")
	e.srv.Sample()
	e.clock.Add(time.Minute)
	e.srv.Sample()
	use := e.srv.Use()
	if len(use) != 1 || use[0].Session != sid || use[0].Memory <= 0 || use[0].CPU < 0 {
		t.Fatalf("use = %+v", use)
	}
	h := e.srv.UseHistory(e.clock.Now().Add(-time.Hour))
	pts := h[use[0].Project]
	if len(pts) != 2 || pts[1].Sessions != 1 || pts[1].Memory != use[0].Memory {
		t.Fatalf("history = %+v", h)
	}
	// Points older than a day go, and a range after the last point is empty.
	e.clock.Add(25 * time.Hour)
	e.srv.Sample()
	if got := e.srv.UseHistory(time.Time{})[use[0].Project]; len(got) != 1 {
		t.Errorf("kept %d points, want 1", len(got))
	}
	if got := e.srv.UseHistory(e.clock.Now().Add(time.Second)); len(got) != 0 {
		t.Errorf("future history = %+v", got)
	}
}

// The meter keeps a day of points for each project. A removed project must not keep its points for ever.
func TestTheMeterForgetsARemovedProject(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	e.srv.Sample()
	must(t, e.srv.RemoveProject(t.Context(), "app"))

	e.srv.Sample()

	if h := e.srv.UseHistory(time.Time{}); h["app"] != nil || h["p"] == nil {
		t.Errorf("history = %+v, want the points of p only", h)
	}
}

func TestMeterReadsTheUsageOfTheOptions(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(_ *Config, o *Options) {
		o.Usage = func(*child.Process) (child.Usage, error) { return child.Usage{Memory: 48 << 20}, nil }
	})
	sid := e.open()
	e.tool(sid, "whoami")

	e.srv.Sample()

	if use := e.srv.Use(); len(use) != 1 || use[0].Memory != 48<<20 {
		t.Fatalf("use = %+v, want the 48 MiB of the option", use)
	}
}
