package portal

import (
	"cmp"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// chartSeries is the most lines that the chart draws. The rest sum up into "Other" (docs/portal.md, section 9).
const chartSeries = 8

// Sizes of the chart's drawing, in its own units. The SVG scales to the page's width.
const (
	chartW, chartH        = 800, 260
	chartLeft, chartRight = 64, 96
	chartTop, chartBottom = 12, 28
	// chartColumns is how many hover columns the chart has, each with the values at its time.
	chartColumns = 60
	// labelGap is the least room between two end labels.
	labelGap = 14
)

// resourceRanges are the ranges that the page offers.
var resourceRanges = map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour}

// projectUse is a project's use now, against its caps.
type projectUse struct {
	Name        string  `json:"name"`
	Kind        string  `json:"kind"`
	Sessions    int     `json:"sessions"`
	MaxSessions int     `json:"maxSessions"`
	Memory      int64   `json:"memory"`
	CPU         float64 `json:"cpu"`
	// Reserved is what the live sessions reserve, and Cap what MaxSessions sessions would.
	Reserved int64 `json:"reserved"`
	Cap      int64 `json:"cap"`
	// Class is the project's series colour on the chart.
	Class string `json:"-"`
}

// resourceView is the use of the host and of each project.
type resourceView struct {
	Budget   int64                         `json:"budget"`
	Reserved int64                         `json:"reserved"`
	Memory   int64                         `json:"memory"`
	CPU      float64                       `json:"cpu"`
	Projects []projectUse                  `json:"projects"`
	Sessions []gateway.SessionUse          `json:"sessions"`
	History  map[string][]gateway.UsePoint `json:"history"`
	Marks    []gateway.AuditEntry          `json:"marks"`
}

// resourcesOf gives the use now, and the history and marks since a time.
func (p *Portal) resourcesOf(since time.Time) resourceView {
	v := resourceView{Budget: p.budget, Sessions: orEmpty(p.srv.Use()), History: p.srv.UseHistory(since)}
	byProject := map[string]*projectUse{}
	for _, pr := range p.srv.Projects() {
		reserve := p.kind(pr.Kind).MemoryReserve
		u := projectUse{Name: pr.Name, Kind: pr.Kind, Sessions: p.srv.Live(pr.Name), MaxSessions: pr.MaxSessions, Cap: int64(pr.MaxSessions) * reserve}
		u.Reserved = int64(u.Sessions) * reserve
		v.Projects = append(v.Projects, u)
	}
	for i := range v.Projects {
		byProject[v.Projects[i].Name] = &v.Projects[i]
	}
	for _, s := range v.Sessions {
		if u := byProject[s.Project]; u != nil {
			u.Memory += s.Memory
			u.CPU += s.CPU
		}
	}
	for i := range v.Projects {
		v.Reserved += v.Projects[i].Reserved
		v.Memory += v.Projects[i].Memory
		v.CPU += v.Projects[i].CPU
	}
	v.Marks = orEmpty(p.srv.AuditTail(maxMarks, func(e gateway.AuditEntry) bool {
		return !e.Time.Before(since) && (e.Action == "drain" || isEviction(e))
	}))
	return v
}

// maxMarks is how many audit entries the chart takes its marks from.
const maxMarks = 1000

// resourceRange reads the range of a request: 1h, 6h or 24h, which is the default.
func resourceRange(r *http.Request) (string, time.Duration) {
	name := r.URL.Query().Get("range")
	if d, ok := resourceRanges[name]; ok {
		return name, d
	}
	return "24h", resourceRanges["24h"]
}

func (p *Portal) apiResources(w http.ResponseWriter, r *http.Request) {
	_, d := resourceRange(r)
	writeJSON(w, http.StatusOK, p.resourcesOf(p.opt.Now().Add(-d)))
}

func (p *Portal) resourcesPage(w http.ResponseWriter, r *http.Request) {
	name, d := resourceRange(r)
	now := p.opt.Now()
	v := p.resourcesOf(now.Add(-d))
	cpu := r.URL.Query().Get("metric") == "cpu"
	c := buildChart(v, now.Add(-d), now, cpu)
	for i := range v.Projects {
		v.Projects[i].Class = c.class[v.Projects[i].Name]
	}
	evictions := p.srv.AuditTail(maxMarks, func(e gateway.AuditEntry) bool {
		return isEviction(e) && !e.Time.Before(now.Add(-evictionWindow))
	})
	p.render(w, r, http.StatusOK, "resources", "Resources", "resources", resourcesPage{
		V: v, Chart: c, Range: name, Ranges: []string{"1h", "6h", "24h"}, CPU: cpu, Evictions: evictions,
	})
}

// resourcesPage is the data of the Resources page: the use, its chart over the range, the ranges, whether the
// chart shows CPU, and the recent evictions.
type resourcesPage struct {
	V         resourceView
	Chart     chart
	Range     string
	Ranges    []string
	CPU       bool
	Evictions []gateway.AuditEntry
}

// evictionWindow is how far back the Evictions tile counts.
const evictionWindow = 24 * time.Hour

// isEviction reports whether an audit entry is the end of a session that the gateway evicted.
func isEviction(e gateway.AuditEntry) bool { return e.Action == "session.end" && e.Detail == "evicted" }

// chartLine is one series of the chart.
type chartLine struct {
	Name, Class, Points string
	// LabelY is where the end label sits, when the chart labels the ends.
	LabelX, LabelY float64
}

// chartTick is a mark on an axis.
type chartTick struct {
	At    float64
	Label string
}

// chartColumn is a hover column: its place, and the values at its time.
type chartColumn struct {
	X, W  float64
	Title string
}

// chart is the drawing of the resources chart (docs/portal.md, section 6k).
type chart struct {
	W, H, Left, Right, Top, Bottom float64
	// TickX is where the scale's labels end, TickY where the times sit, and PlotH the plot's height.
	TickX, TickY, PlotH float64
	Lines               []chartLine
	YTicks, XTicks      []chartTick
	Marks               []chartTick
	Columns             []chartColumn
	// EndLabels is true when the lines are few enough to name at their ends.
	EndLabels bool
	class     map[string]string
}

// series folds the history into at most chartSeries lines: the biggest by their peak, and the rest into "Other". The
// lines are in the order of their names, with "Other" last, so that a project keeps its colour (docs/portal.md,
// section 6k).
func series(h map[string][]gateway.UsePoint, value func(gateway.UsePoint) float64) (names []string, lines map[string][]gateway.UsePoint) {
	peak := map[string]float64{}
	for name, pts := range h {
		for _, pt := range pts {
			peak[name] = max(peak[name], value(pt))
		}
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(cmp.Compare(peak[b], peak[a]), cmp.Compare(a, b)) })
	lines = map[string][]gateway.UsePoint{}
	for i, name := range names {
		if i < chartSeries-1 || len(names) == chartSeries {
			lines[name] = h[name]
			continue
		}
		lines["Other"] = addPoints(lines["Other"], h[name])
	}
	if len(names) > chartSeries {
		names = names[:chartSeries-1]
		slices.Sort(names)
		return append(names, "Other"), lines
	}
	slices.Sort(names)
	return names, lines
}

// addPoints sums two series of points by their time.
func addPoints(a, b []gateway.UsePoint) []gateway.UsePoint {
	at := map[time.Time]int{}
	for i, pt := range a {
		at[pt.At] = i
	}
	for _, pt := range b {
		if i, ok := at[pt.At]; ok {
			a[i].Memory += pt.Memory
			a[i].CPU += pt.CPU
			a[i].Sessions += pt.Sessions
			continue
		}
		at[pt.At] = len(a)
		a = append(a, pt)
	}
	slices.SortFunc(a, func(x, y gateway.UsePoint) int { return x.At.Compare(y.At) })
	return a
}

// buildChart draws the memory, or the CPU, of each project from since to now.
func buildChart(v resourceView, since, now time.Time, cpu bool) chart {
	value := func(pt gateway.UsePoint) float64 { return float64(pt.Memory) }
	format := func(f float64) string { return size(int64(f)) }
	if cpu {
		value = func(pt gateway.UsePoint) float64 { return pt.CPU }
		format = cores
	}
	c := chart{
		W: chartW, H: chartH, Left: chartLeft, Right: chartW - chartRight, Top: chartTop, Bottom: chartH - chartBottom,
		TickX: chartLeft - 8, TickY: chartH - chartBottom + 18, PlotH: chartH - chartBottom - chartTop, class: map[string]string{},
	}
	names, lines := series(v.History, value)
	top := 0.0
	for _, pts := range lines {
		for _, pt := range pts {
			top = max(top, value(pt))
		}
	}
	top = niceTop(top, cpu)
	x := func(t time.Time) float64 {
		return c.Left + (c.Right-c.Left)*float64(t.Sub(since))/float64(now.Sub(since))
	}
	y := func(f float64) float64 { return c.Bottom - (c.Bottom-c.Top)*f/top }
	for i, name := range names {
		line := chartLine{Name: name, Class: "s" + strconv.Itoa(i+1)}
		c.class[name] = line.Class
		var points strings.Builder
		for _, pt := range lines[name] {
			fmt.Fprintf(&points, "%.1f,%.1f ", x(pt.At), y(value(pt)))
			line.LabelX, line.LabelY = x(pt.At)+6, y(value(pt))
		}
		line.Points = points.String()
		c.Lines = append(c.Lines, line)
	}
	c.EndLabels = len(c.Lines) <= 4
	spreadLabels(c.Lines, c.Top, c.Bottom)
	for i := range 5 {
		f := top * float64(i) / 4
		c.YTicks = append(c.YTicks, chartTick{At: y(f), Label: format(f)})
	}
	for i := range 5 {
		t := since.Add(now.Sub(since) * time.Duration(i) / 4)
		c.XTicks = append(c.XTicks, chartTick{At: x(t), Label: t.Local().Format("15:04")})
	}
	for _, m := range v.Marks {
		word := "Drain"
		if m.Action == "session.end" {
			word = "Evicted " + m.Session + " in " + m.Project
		}
		c.Marks = append(c.Marks, chartTick{At: x(m.Time), Label: word + " at " + m.Time.Local().Format("15:04")})
	}
	c.Columns = columns(c, names, lines, since, now, value, format)
	return c
}

// columns gives the hover columns: each names the values of every line at the column's middle.
func columns(c chart, names []string, lines map[string][]gateway.UsePoint, since, now time.Time,
	value func(gateway.UsePoint) float64, format func(float64) string,
) []chartColumn {
	out := make([]chartColumn, 0, chartColumns)
	step := now.Sub(since) / chartColumns
	w := (c.Right - c.Left) / chartColumns
	for i := range chartColumns {
		mid := since.Add(step*time.Duration(i) + step/2)
		var title strings.Builder
		title.WriteString(mid.Local().Format("15:04"))
		for _, name := range names {
			if pt, ok := nearest(lines[name], mid, step); ok {
				title.WriteString("\n" + name + ": " + format(value(pt)))
			}
		}
		out = append(out, chartColumn{X: c.Left + w*float64(i), W: w, Title: title.String()})
	}
	return out
}

// nearest gives the point closest to a time, when one is within a step of it.
func nearest(pts []gateway.UsePoint, at time.Time, step time.Duration) (gateway.UsePoint, bool) {
	i, _ := slices.BinarySearchFunc(pts, at, func(pt gateway.UsePoint, t time.Time) int { return pt.At.Compare(t) })
	best, ok := gateway.UsePoint{}, false
	for _, j := range []int{i - 1, i} {
		if j >= 0 && j < len(pts) && absDur(pts[j].At.Sub(at)) <= step && (!ok || absDur(pts[j].At.Sub(at)) < absDur(best.At.Sub(at))) {
			best, ok = pts[j], true
		}
	}
	return best, ok
}

func absDur(d time.Duration) time.Duration { return max(d, -d) }

// spreadLabels moves the end labels apart, so that no two overlap, and keeps them inside the plot.
func spreadLabels(lines []chartLine, top, bottom float64) {
	order := make([]int, len(lines))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(lines[a].LabelY, lines[b].LabelY) })
	for k, i := range order {
		lines[i].LabelY = max(lines[i].LabelY, top+labelGap/2)
		if k > 0 {
			lines[i].LabelY = max(lines[i].LabelY, lines[order[k-1]].LabelY+labelGap)
		}
	}
	for k := len(order) - 1; k >= 0; k-- {
		i := order[k]
		lines[i].LabelY = min(lines[i].LabelY, bottom)
		if k < len(order)-1 {
			lines[i].LabelY = min(lines[i].LabelY, lines[order[k+1]].LabelY-labelGap)
		}
	}
}

// niceTop rounds the top of the scale up to a round number: a power of two of MiB for memory, a quarter core for
// CPU. An empty chart still has a scale.
func niceTop(top float64, cpu bool) float64 {
	if cpu {
		return max(0.25, math.Ceil(top*4)/4)
	}
	mib := float64(int64(1) << 20)
	return max(64*mib, math.Exp2(math.Ceil(math.Log2(max(top, 1)/mib)))*mib)
}

// cores writes a CPU use in cores.
func cores(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) + " cores" }

func (p *Portal) resourceRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/resources", p.apiResources)
	m.HandleFunc("GET "+h+"/resources", p.resourcesPage)
}
