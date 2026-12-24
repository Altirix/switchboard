package portal

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// The page and the API are tested through HTTP. The chart is tested through buildChart, which takes a view and gives
// the drawing. Each chart test checks the drawing against the chart's own axes, so a change of size or style does not
// break it (docs/testing.md).

func TestResourcesPageWithoutSamples(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")

	body := e.get("/local/resources", http.StatusOK)

	contains(t, body, "No samples yet.", "app")
}

func TestResourcesPageDrawsTheSampledHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.srv.Sample()
	e.srv.Sample()

	body := e.get("/local/resources", http.StatusOK)

	contains(t, body, "Memory used</h2>", `aria-current="true">24h<`, `class="line s1"`, `class="legend"`, "1 of 2")
}

func TestResourcesPageNamesDrainsAndEvictions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	e.srv.Sample()
	e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "drain", Target: "local"})
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s1", Action: "session.end", Detail: "evicted"})

	body := e.get("/local/resources", http.StatusOK)

	contains(t, body, "Drain at", "Evicted s1 in app")
}

func TestResourcesPageShowsCPUOverTheChosenRange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")

	body := e.get("/local/resources?range=1h&metric=cpu", http.StatusOK)

	contains(t, body, "CPU used</h2>", `aria-current="true">1h<`, "cores")
}

func TestResourcesPageFallsBackTo24hForAnUnknownRange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")

	body := e.get("/local/resources?range=7d", http.StatusOK)

	contains(t, body, "Memory used</h2>", `aria-current="true">24h<`)
}

func TestResourcesAPIGivesTheSessionsAndHistory(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.srv.Sample()
	e.srv.Sample()

	v := resourcesFromAPI(t, e, "6h")

	if len(v.Sessions) != 1 || len(v.History["app"]) != 2 {
		t.Errorf("sessions = %+v, history = %+v", v.Sessions, v.History)
	}
}

func TestResourcesAPITotalsAreTheSumOfTheSessions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	e.srv.Sample()

	v := resourcesFromAPI(t, e, "24h")

	var memory int64
	var cpu float64
	for _, s := range v.Sessions {
		memory += s.Memory
		cpu += s.CPU
	}
	var reserved int64
	for _, u := range v.Projects {
		reserved += u.Reserved
		if u.Name == "app" && (u.Memory != memory || u.CPU != cpu) {
			t.Errorf("app uses %d bytes and %v cores; its sessions use %d and %v", u.Memory, u.CPU, memory, cpu)
		}
	}
	if v.Memory != memory || v.CPU != cpu || v.Reserved != reserved {
		t.Errorf("totals = %d bytes, %v cores, %d reserved; want %d, %v, %d", v.Memory, v.CPU, v.Reserved, memory, cpu, reserved)
	}
}

func TestResourcesAPIMarksOnlyDrainsAndEvictionsInTheRange(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "drain", Target: "local"})
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s1", Action: "session.end", Detail: "evicted"})
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s2", Action: "session.end", Detail: "idle"})
	e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "drain", Target: "old", Time: time.Now().Add(-48 * time.Hour)})

	v := resourcesFromAPI(t, e, "24h")

	var got []string
	for _, m := range v.Marks {
		got = append(got, m.Action+" "+m.Target+m.Session)
	}
	slices.Sort(got)
	if strings.Join(got, ", ") != "drain local, session.end s1" {
		t.Errorf("marks = %v", got)
	}
}

func TestChartDrawsEverythingInsideTheDrawing(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{
		History: map[string][]gateway.UsePoint{"a": {{At: since, Memory: 0}, {At: now, Memory: 100 << 20}}},
		Marks:   []gateway.AuditEntry{{Time: now, Action: "drain"}},
	}

	c := buildChart(v, since, now, false)

	inside := func(what string, x, y float64) {
		if x < 0 || x > c.W || y < 0 || y > c.H {
			t.Errorf("%s at %v,%v is outside the %vx%v drawing", what, x, y, c.W, c.H)
		}
	}
	for _, p := range pointsOf(t, c, "a") {
		inside("a point", p.x, p.y)
	}
	for _, tick := range c.XTicks {
		inside("time tick "+tick.Label, tick.At, c.TickY)
	}
	for _, tick := range c.YTicks {
		inside("scale tick "+tick.Label, c.TickX, tick.At)
	}
	for _, m := range c.Marks {
		inside("mark", m.At, c.Top)
	}
}

func TestChartHeightIsProportionalToTheValue(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{
		"a": {{At: now, Memory: 10 << 20}},
		"b": {{At: now, Memory: 20 << 20}},
	}}

	c := buildChart(v, since, now, false)

	baseline := c.YTicks[0].At
	a, b := pointsOf(t, c, "a")[0], pointsOf(t, c, "b")[0]
	if !near(baseline-b.y, 2*(baseline-a.y)) {
		t.Errorf("a at height %v, b at height %v; want b twice as high", baseline-a.y, baseline-b.y)
	}
}

func TestChartZeroSitsOnTheBaseline(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: now, Memory: 0}}}}

	c := buildChart(v, since, now, false)

	if p := pointsOf(t, c, "a")[0]; !near(p.y, c.YTicks[0].At) {
		t.Errorf("zero at %v, the baseline at %v", p.y, c.YTicks[0].At)
	}
}

func TestChartPeakIsNotAboveTheTopOfTheScale(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: now, Memory: 100 << 20}}}}

	c := buildChart(v, since, now, false)

	top := c.YTicks[len(c.YTicks)-1].At
	if p := pointsOf(t, c, "a")[0]; p.y < top-0.1 {
		t.Errorf("the peak is at %v, above the top of the scale at %v", p.y, top)
	}
}

func TestChartPointsLineUpWithTheTimeAxis(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	times := []time.Time{since, since.Add(30 * time.Minute), now}
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: times[0]}, {At: times[1]}, {At: times[2]}}}}

	c := buildChart(v, since, now, false)

	for i, p := range pointsOf(t, c, "a") {
		if want := tickAt(t, c.XTicks, times[i]); !near(p.x, want) {
			t.Errorf("point at %v is at x %v, its tick at %v", times[i], p.x, want)
		}
	}
}

func TestChartMarksLineUpWithTheTimeAxis(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	at := since.Add(30 * time.Minute)
	v := resourceView{Marks: []gateway.AuditEntry{{Time: at, Action: "drain"}}}

	c := buildChart(v, since, now, false)

	if len(c.Marks) != 1 || !near(c.Marks[0].At, tickAt(t, c.XTicks, at)) {
		t.Errorf("marks = %+v, ticks = %+v", c.Marks, c.XTicks)
	}
}

func TestChartHoverColumnsTileThePlot(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)

	c := buildChart(resourceView{}, since, now, false)

	x := tickAt(t, c.XTicks, since)
	for i, col := range c.Columns {
		if !near(col.X, x) || col.W <= 0 {
			t.Fatalf("column %d is at %v, width %v; want it to start at %v", i, col.X, col.W, x)
		}
		x += col.W
	}
	if end := tickAt(t, c.XTicks, now); !near(x, end) {
		t.Errorf("the columns end at %v, the plot at %v", x, end)
	}
}

func TestChartHoverColumnShowsTheValueBeneathIt(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: since.Add(30 * time.Minute), Memory: 1 << 20}}}}

	c := buildChart(v, since, now, false)

	col := columnOver(t, c, pointsOf(t, c, "a")[0].x)
	if !strings.Contains(col.Title, "a: "+size(1<<20)) {
		t.Errorf("the column over the point says %q", col.Title)
	}
}

func TestChartHoverColumnFarFromAnyPointShowsNoValue(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: now, Memory: 1 << 20}}}}

	c := buildChart(v, since, now, false)

	if first := c.Columns[0]; strings.Contains(first.Title, "a: ") {
		t.Errorf("the column an hour from the point says %q", first.Title)
	}
}

func TestChartWithoutHistoryStillHasAScale(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)

	c := buildChart(resourceView{}, since, now, false)

	if len(c.Lines) != 0 || len(c.YTicks) < 2 || c.YTicks[len(c.YTicks)-1].At >= c.YTicks[0].At {
		t.Errorf("lines = %+v, y ticks = %+v", c.Lines, c.YTicks)
	}
}

func TestChartCPUScaleIsInCores(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: now, CPU: 0.4}}}}

	c := buildChart(v, since, now, true)

	for _, tick := range c.YTicks {
		if !strings.HasSuffix(tick.Label, " cores") {
			t.Errorf("y tick %q is not in cores", tick.Label)
		}
	}
}

func TestChartDrawsEveryProjectWhenTheyFit(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{}}
	for i := range chartSeries {
		v.History["p"+strconv.Itoa(i)] = []gateway.UsePoint{{At: now, Memory: int64(i+1) << 20}}
	}

	c := buildChart(v, since, now, false)

	if got := lineNames(c); len(got) != chartSeries || strings.Contains(strings.Join(got, " "), "Other") {
		t.Errorf("lines = %v", got)
	}
}

func TestChartFoldsTheSmallestProjectsIntoOther(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{}}
	for i := range chartSeries + 2 {
		v.History["p"+strconv.Itoa(i)] = []gateway.UsePoint{{At: now, Memory: int64(i+1) << 20}}
	}

	c := buildChart(v, since, now, false)

	got := strings.Join(lineNames(c), " ")
	if want := "p3 p4 p5 p6 p7 p8 p9 Other"; got != want {
		t.Errorf("lines = %s, want %s", got, want)
	}
}

func TestChartOtherIsTheSumOfTheFoldedProjectsAtEachTime(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	early, late := since.Add(15*time.Minute), since.Add(45*time.Minute)
	v := resourceView{History: map[string][]gateway.UsePoint{
		"small1": {{At: early, Memory: 1 << 20}, {At: late, Memory: 1 << 20}},
		"small2": {{At: early, Memory: 2 << 20}},
	}}
	for i := range chartSeries - 1 {
		v.History["big"+strconv.Itoa(i)] = []gateway.UsePoint{{At: now, Memory: 100 << 20}}
	}

	c := buildChart(v, since, now, false)

	other := pointsOf(t, c, "Other")
	if len(other) != 2 || other[0].x >= other[1].x {
		t.Fatalf("Other = %+v; want two points in time order", other)
	}
	for _, want := range []struct {
		x     float64
		title string
	}{{other[0].x, "Other: " + size(3<<20)}, {other[1].x, "Other: " + size(1<<20)}} {
		if col := columnOver(t, c, want.x); !strings.Contains(col.Title, want.title) {
			t.Errorf("column says %q, want %q", col.Title, want.title)
		}
	}
}

func TestChartEndLabelsOfCloseLinesDoNotOverlap(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{
		"a": {{At: now, Memory: 10 << 20}},
		"b": {{At: now, Memory: 10<<20 + 1}},
		"c": {{At: now, Memory: 10<<20 + 2}},
	}}

	c := buildChart(v, since, now, false)

	ys := labelsOf(c)
	if ys["c"]+labelGap > ys["b"] || ys["b"]+labelGap > ys["a"] {
		t.Errorf("labels = %v; want the larger value higher, at least %d apart", ys, labelGap)
	}
}

func TestChartEndLabelsStayInsideThePlot(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{
		"top":    {{At: now, Memory: 64 << 20}},
		"bottom": {{At: now, Memory: 0}},
	}}

	c := buildChart(v, since, now, false)

	top, baseline := c.YTicks[len(c.YTicks)-1].At, c.YTicks[0].At
	for name, y := range labelsOf(c) {
		if y < top || y > baseline {
			t.Errorf("label %s at %v is outside %v to %v", name, y, top, baseline)
		}
	}
}

func TestChartEndLabelsStayAtTheirLinesWhenApart(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{
		"a": {{At: now, Memory: 10 << 20}},
		"b": {{At: now, Memory: 40 << 20}},
	}}

	c := buildChart(v, since, now, false)

	ys := labelsOf(c)
	for _, name := range []string{"a", "b"} {
		if p := pointsOf(t, c, name)[0]; !near(ys[name], p.y) {
			t.Errorf("label %s at %v, its line ends at %v", name, ys[name], p.y)
		}
	}
}

func TestChartLabelsFewLinesAtTheirEnds(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: now}}, "b": {{At: now}}}}

	c := buildChart(v, since, now, false)

	if !c.EndLabels {
		t.Error("two lines are not labelled at their ends")
	}
}

func TestChartLabelsManyLinesInTheLegend(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{}}
	for i := range chartSeries {
		v.History["p"+strconv.Itoa(i)] = []gateway.UsePoint{{At: now}}
	}

	c := buildChart(v, since, now, false)

	if c.EndLabels {
		t.Errorf("%d lines are labelled at their ends", chartSeries)
	}
}

func TestChartScaleLabelsSitLeftOfThePlot(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)

	c := buildChart(resourceView{}, since, now, false)

	if plotLeft := tickAt(t, c.XTicks, since); c.TickX >= plotLeft {
		t.Errorf("scale labels end at x %v, the plot starts at %v", c.TickX, plotLeft)
	}
}

func TestChartTimeLabelsSitBelowThePlot(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)

	c := buildChart(resourceView{}, since, now, false)

	if baseline := c.YTicks[0].At; c.TickY <= baseline {
		t.Errorf("time labels at y %v, the baseline at %v", c.TickY, baseline)
	}
}

func TestChartHoverColumnsSpanTheHeightOfThePlot(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)

	c := buildChart(resourceView{}, since, now, false)

	top, baseline := c.YTicks[len(c.YTicks)-1].At, c.YTicks[0].At
	if c.Top != top || !near(c.Top+c.PlotH, baseline) {
		t.Errorf("columns run from %v for %v; the plot runs from %v to %v", c.Top, c.PlotH, top, baseline)
	}
}

func TestChartEndLabelsSitRightOfTheirLines(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	v := resourceView{History: map[string][]gateway.UsePoint{"a": {{At: since}, {At: since.Add(30 * time.Minute)}}}}

	c := buildChart(v, since, now, false)

	end := pointsOf(t, c, "a")[1]
	if l := c.Lines[0]; l.LabelX <= end.x {
		t.Errorf("label at x %v, the line ends at %v", l.LabelX, end.x)
	}
}

func TestChartOtherSumsCPUInTheCPUChart(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	at := since.Add(30 * time.Minute)
	v := resourceView{History: map[string][]gateway.UsePoint{
		"small1": {{At: at, CPU: 0.25}},
		"small2": {{At: at, CPU: 0.5}},
	}}
	for i := range chartSeries - 1 {
		v.History["big"+strconv.Itoa(i)] = []gateway.UsePoint{{At: now, CPU: 4}}
	}

	c := buildChart(v, since, now, true)

	col := columnOver(t, c, pointsOf(t, c, "Other")[0].x)
	if want := "Other: " + cores(0.75); !strings.Contains(col.Title, want) {
		t.Errorf("column says %q, want %q", col.Title, want)
	}
}

func TestNiceTopRoundsMemoryUpToAPowerOfTwo(t *testing.T) {
	t.Parallel()

	got := niceTop(100<<20, false)

	if got != 128<<20 {
		t.Errorf("niceTop(100 MiB) = %v", got)
	}
}

func TestNiceTopHasAFloorForSmallMemory(t *testing.T) {
	t.Parallel()

	got := niceTop(3<<20, false)

	if got != 64<<20 {
		t.Errorf("niceTop(3 MiB) = %v", got)
	}
}

func TestNiceTopRoundsCPUUpToAQuarterCore(t *testing.T) {
	t.Parallel()

	got := niceTop(0.6, true)

	if got != 0.75 {
		t.Errorf("niceTop(0.6 cores) = %v", got)
	}
}

func TestNiceTopHasAFloorForSmallCPU(t *testing.T) {
	t.Parallel()

	got := niceTop(0, true)

	if got != 0.25 {
		t.Errorf("niceTop(0 cores) = %v", got)
	}
}

// resourcesFromAPI reads the resources API over a range.
func resourcesFromAPI(t *testing.T, e *env, rng string) resourceView {
	t.Helper()
	var v resourceView
	if err := json.Unmarshal([]byte(e.get("/api/v1/resources?range="+rng, http.StatusOK)), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

type point struct{ x, y float64 }

// pointsOf reads the points of a chart's line from its SVG points.
func pointsOf(t *testing.T, c chart, name string) []point {
	t.Helper()
	for _, l := range c.Lines {
		if l.Name != name {
			continue
		}
		var out []point
		for _, f := range strings.Fields(l.Points) {
			var p point
			if _, err := fmt.Sscanf(f, "%f,%f", &p.x, &p.y); err != nil {
				t.Fatal(err)
			}
			out = append(out, p)
		}
		return out
	}
	t.Fatalf("no line %s in %+v", name, c.Lines)
	return nil
}

// tickAt gives the place of the time axis tick that names a time.
func tickAt(t *testing.T, ticks []chartTick, at time.Time) float64 {
	t.Helper()
	label := at.Local().Format("15:04")
	for _, tick := range ticks {
		if tick.Label == label {
			return tick.At
		}
	}
	t.Fatalf("no tick %s in %+v", label, ticks)
	return 0
}

// columnOver gives the hover column over a place on the plot.
func columnOver(t *testing.T, c chart, x float64) chartColumn {
	t.Helper()
	for _, col := range c.Columns {
		if col.X <= x && x < col.X+col.W {
			return col
		}
	}
	t.Fatalf("no column over %v", x)
	return chartColumn{}
}

func lineNames(c chart) []string {
	var out []string
	for _, l := range c.Lines {
		out = append(out, l.Name)
	}
	return out
}

func labelsOf(c chart) map[string]float64 {
	out := map[string]float64{}
	for _, l := range c.Lines {
		out[l.Name] = l.LabelY
	}
	return out
}

// near allows for the one decimal place of the SVG points.
func near(got, want float64) bool { return math.Abs(got-want) <= 0.1 }

func TestTheEvictionsTileCountsTheEvictionsOfTheLastDay(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")
	last := time.Now().Add(-time.Hour)
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s0", Action: "session.end", Detail: "evicted", Time: time.Now().Add(-25 * time.Hour)})
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s1", Action: "session.end", Detail: "evicted", Time: time.Now().Add(-3 * time.Hour)})
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s2", Action: "session.end", Detail: "evicted", Time: last})
	e.srv.Audit(gateway.AuditEntry{Actor: "gateway", Project: "app", Session: "s3", Action: "session.end", Detail: "idle"})

	// Act
	body := e.get("/local/resources", http.StatusOK)

	// Assert
	contains(t, body, `<p class="tile-label">Evictions</p><p class="tile-value">2</p>`, "the last at <time", ">"+last.Local().Format("15:04:05")+"<")
}

func TestTheEvictionsTileSaysWhenThereWereNone(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")

	// Act
	body := e.get("/local/resources", http.StatusOK)

	// Assert
	contains(t, body, `<p class="tile-label">Evictions</p><p class="tile-value">0</p>`, "None in the last 24 h")
}

func TestEachProjectHasTheColourOfItsOwnLine(t *testing.T) {
	t.Parallel()
	d := resourcesPage{Chart: chart{Lines: []chartLine{{Name: "app", Class: "one"}, {Name: "web", Class: "two"}}}}

	app, web, none := d.Class("app"), d.Class("web"), d.Class("other")

	if app != "one" || web != "two" || none != "" {
		t.Errorf("classes = %q, %q, %q", app, web, none)
	}
}
