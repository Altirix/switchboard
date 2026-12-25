package edge

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// secondsBounds are the upper bounds of the histogram of call times.
var secondsBounds = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600}

// metrics are the counters of /metrics, in the text format of Prometheus. Each label has few values: the config
// names the paths and servers, the caller's edge names the clients, and a tool that its server does not list is _OTHER.
type metrics struct {
	mu       sync.Mutex
	calls    map[string]int
	refusals map[string]int
	up       map[string]int
	seconds  map[string]*histogram
}

type histogram struct {
	buckets []int
	count   int
	sum     float64
}

func newMetrics() *metrics {
	return &metrics{calls: map[string]int{}, refusals: map[string]int{}, up: map[string]int{}, seconds: map[string]*histogram{}}
}

// labels writes pairs of a name and a value as Prometheus labels.
func labels(pairs ...string) string {
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(pairs[i] + `="` + escape.Replace(pairs[i+1]) + `"`)
	}
	return b.String()
}

// called counts a tools/call that ended.
func (m *metrics) called(path, server, tool, client, result string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[labels("path", path, "server", server, "tool", tool, "client", client, "result", result)]++
	h := m.seconds[labels("path", path)]
	if h == nil {
		h = &histogram{buckets: make([]int, len(secondsBounds))}
		m.seconds[labels("path", path)] = h
	}
	h.count++
	h.sum += d.Seconds()
	for i, bound := range secondsBounds {
		if d.Seconds() <= bound {
			h.buckets[i]++
		}
	}
}

// refused counts a request that the edge refused.
func (m *metrics) refused(path, client, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refusals[labels("path", path, "client", client, "reason", reason)]++
}

// answered notes whether the server answered the last time.
func (m *metrics) answered(server string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.up[labels("server", server)] = 0
	if ok {
		m.up[labels("server", server)] = 1
	}
}

// ServeHTTP answers GET /metrics.
func (m *metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	m.write(w)
}

func (m *metrics) write(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	family := func(name, kind, help string, values map[string]int) {
		_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
		for _, l := range slices.Sorted(maps.Keys(values)) {
			_, _ = fmt.Fprintf(w, "%s{%s} %d\n", name, l, values[l])
		}
	}
	family("switchboard_edge_calls_total", "counter", "Tool calls that ended.", m.calls)
	family("switchboard_edge_refusals_total", "counter", "Requests that the edge refused.", m.refusals)
	family("switchboard_edge_server_up", "gauge", "Whether the server answered the last time.", m.up)
	const name = "switchboard_edge_call_seconds"
	_, _ = fmt.Fprintf(w, "# HELP %s Time of the tool calls.\n# TYPE %s histogram\n", name, name)
	for _, l := range slices.Sorted(maps.Keys(m.seconds)) {
		h := m.seconds[l]
		for i, bound := range secondsBounds {
			_, _ = fmt.Fprintf(w, "%s_bucket{%s,le=\"%g\"} %d\n", name, l, bound, h.buckets[i])
		}
		_, _ = fmt.Fprintf(w, "%s_bucket{%s,le=\"+Inf\"} %d\n%s_sum{%s} %g\n%s_count{%s} %d\n", name, l, h.count, name, l, h.sum, name, l, h.count)
	}
}
