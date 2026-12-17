package portal

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

func TestResources(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	contains(t, e.get("/local/resources", http.StatusOK), "No samples yet.", "app")

	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.srv.Sample()
	e.srv.Sample()
	e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "drain", Target: "local"})
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s1", Action: "session.end", Detail: "evicted"})
	body := e.get("/local/resources", http.StatusOK)
	contains(t, body, "Memory, last 24h", `class="line s1"`, `class="line s2"`, `class="legend"`, "Drain at", "Evicted s1 in app", "1 of 2")
	contains(t, e.get("/local/resources?range=1h&metric=cpu", http.StatusOK), "CPU, last 1h", "cores")

	var v resourceView
	if err := json.Unmarshal([]byte(e.get("/api/v1/resources?range=6h", http.StatusOK)), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Sessions) != 1 || v.Memory <= 0 || len(v.History["app"]) != 2 || len(v.Marks) != 2 {
		t.Errorf("view = %+v", v)
	}
}

func TestChartSeries(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	h := map[string][]gateway.UsePoint{}
	for i := range 10 {
		name := "p" + strconv.Itoa(i)
		h[name] = []gateway.UsePoint{{At: now.Add(-time.Hour), Memory: int64(i+1) << 20}, {At: now, Memory: int64(i+1) << 20, CPU: 0.5}}
	}
	h["p0"] = append(h["p0"], gateway.UsePoint{At: now.Add(-30 * time.Minute), Memory: 1 << 20})
	c := buildChart(resourceView{History: h}, now.Add(-2*time.Hour), now, false)
	if len(c.Lines) != chartSeries || c.Lines[0].Name != "p3" || c.Lines[chartSeries-1].Name != "Other" || c.EndLabels {
		t.Fatalf("lines = %+v", c.Lines)
	}
	if !strings.Contains(c.Columns[len(c.Columns)-1].Title, "p9: 10.0 MiB\nOther: 6.0 MiB") {
		t.Errorf("last column = %q", c.Columns[len(c.Columns)-1].Title)
	}
	cpu := buildChart(resourceView{History: map[string][]gateway.UsePoint{"a": h["p1"], "b": h["p2"]}}, now.Add(-2*time.Hour), now, true)
	if !cpu.EndLabels || cpu.YTicks[4].Label != "0.50 cores" {
		t.Errorf("cpu chart = %+v", cpu.YTicks)
	}
	if a, b := cpu.Lines[0].LabelY, cpu.Lines[1].LabelY; b-a < labelGap && a-b < labelGap {
		t.Errorf("end labels overlap: %v and %v", a, b)
	}
	if got := niceTop(3<<20, false); got != 64<<20 {
		t.Errorf("niceTop = %v", got)
	}
	if got := niceTop(100<<20, false); got != 128<<20 {
		t.Errorf("niceTop = %v", got)
	}
}
