package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// This file is the Endpoints page: every MCP endpoint of the lab, read-only, from the metrics store (docs/design.md,
// section 12.5). The portal measures nothing itself.

const (
	// endpointsTTL is how long the portal keeps an answer of the metrics store, so that pages do not query it each time.
	endpointsTTL = 30 * time.Second
	// endpointsTimeout limits the queries of one read.
	endpointsTimeout = 5 * time.Second
)

// The probe's metrics. Each has the label target, and mcp_probe_up may have the label profile.
const (
	metricUp      = "mcp_probe_up"
	metricTools   = "mcp_probe_tools"
	metricSeconds = "mcp_probe_seconds"
)

// Endpoint is a row of the Endpoints page.
type Endpoint struct {
	Target  string `json:"target"`
	Profile string `json:"profile,omitempty"`
	Up      bool   `json:"up"`
	// Tools, Seconds, Calls and Errors are -1 when the metrics store has no value.
	Tools   int     `json:"tools"`
	Seconds float64 `json:"seconds"`
	Calls   float64 `json:"calls"`
	Errors  float64 `json:"errors"`
	// Dashboard and Sessions are links, or empty.
	Dashboard string `json:"dashboard,omitempty"`
	Sessions  string `json:"sessions,omitempty"`
	// Gateway is the host whose gateway runs the target, as a project or a kind without projects, or empty.
	Gateway string `json:"gateway,omitempty"`
}

// endpointsRead is one read of the metrics store.
type endpointsRead struct {
	List []Endpoint `json:"endpoints"`
	At   time.Time  `json:"at"`
	// Err is why the read failed, or empty.
	Err string `json:"error,omitempty"`
}

// endpointsCache keeps the last read for endpointsTTL.
type endpointsCache struct {
	mu   sync.Mutex
	last endpointsRead
}

// endpoints gives the last read when it is fresh, or reads the metrics store again.
func (p *Portal) endpoints(ctx context.Context) endpointsRead {
	c := &p.endpointsCache
	c.mu.Lock()
	defer c.mu.Unlock()
	now := p.opt.Now()
	if !c.last.At.IsZero() && now.Sub(c.last.At) < endpointsTTL {
		return c.last
	}
	// The next viewers get this read too, so it goes on when this viewer leaves.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endpointsTimeout)
	defer cancel()
	list, err := p.readEndpoints(ctx)
	c.last = endpointsRead{List: list, At: now}
	if err != nil {
		c.last.Err = err.Error()
	}
	return c.last
}

// readEndpoints queries the metrics store. The up metric gives the rows. The others fill them, where they have a value.
func (p *Portal) readEndpoints(ctx context.Context) ([]Endpoint, error) {
	cfg := p.cfg.Endpoints
	up, err := p.promQuery(ctx, metricUp)
	if err != nil {
		return nil, err
	}
	rows := map[string]*Endpoint{}
	for _, s := range up {
		target := s.Metric["target"]
		if target == "" {
			continue
		}
		rows[target] = &Endpoint{
			Target: target, Profile: s.Metric["profile"], Up: s.Value == 1, Tools: -1, Seconds: -1, Calls: -1, Errors: -1,
			Dashboard: dashboard(cfg.DashboardURL, target),
		}
	}
	fill := []struct {
		query string
		set   func(*Endpoint, float64)
	}{
		{metricTools, func(e *Endpoint, v float64) { e.Tools = int(v) }},
		{metricSeconds, func(e *Endpoint, v float64) { e.Seconds = v }},
		{cfg.CallsQuery, func(e *Endpoint, v float64) { e.Calls = v }},
		{cfg.ErrorsQuery, func(e *Endpoint, v float64) { e.Errors = v }},
	}
	for _, f := range fill {
		if f.query == "" {
			continue
		}
		samples, err := p.promQuery(ctx, f.query)
		if err != nil {
			return nil, err
		}
		for _, s := range samples {
			if e := rows[s.Metric["target"]]; e != nil {
				f.set(e, s.Value)
			}
		}
	}
	list := make([]Endpoint, 0, len(rows))
	for _, e := range rows {
		list = append(list, *e)
	}
	// Down first, then by target.
	slices.SortFunc(list, func(a, b Endpoint) int {
		if a.Up != b.Up {
			if a.Up {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.Target, b.Target)
	})
	return list, nil
}

// promSample is one series of an instant query.
type promSample struct {
	Metric map[string]string
	Value  float64
}

// promQuery runs an instant query on the metrics store's HTTP API.
func (p *Portal) promQuery(ctx context.Context, query string) ([]promSample, error) {
	u := p.cfg.Endpoints.MetricsURL + "/api/v1/query?" + url.Values{"query": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.opt.Client.Do(req)
	if err != nil {
		return nil, errors.New("the metrics store is not reachable")
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("the metrics store answered HTTP %d, not a query result", resp.StatusCode)
	}
	if body.Status != "success" {
		return nil, fmt.Errorf("the metrics store refused the query %q: %s", query, body.Error)
	}
	if body.Data.ResultType != "vector" {
		return nil, fmt.Errorf("the query %q gives a %s, not a vector", query, body.Data.ResultType)
	}
	out := make([]promSample, 0, len(body.Data.Result))
	for _, r := range body.Data.Result {
		s, _ := r.Value[1].(string)
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			continue
		}
		out = append(out, promSample{Metric: r.Metric, Value: v})
	}
	return out, nil
}

// dashboard puts the target in the dashboard address, or gives empty.
func dashboard(tmpl, target string) string {
	if tmpl == "" {
		return ""
	}
	return strings.ReplaceAll(tmpl, "{target}", url.QueryEscape(target))
}

// withGateways gives a copy of a read whose rows name the host that runs each target, and link to its sessions. A
// target is a project of a host, or a kind without projects, which the host lists as a project too.
func (p *Portal) withGateways(ctx context.Context, read endpointsRead) endpointsRead {
	hosts, _ := p.labHosts(ctx)
	runs := map[string]string{}
	for _, h := range hosts {
		for _, hp := range h.Info.Projects {
			if _, ok := runs[hp.Name]; !ok {
				runs[hp.Name] = h.Name
			}
		}
	}
	read.List = slices.Clone(read.List)
	for i := range read.List {
		e := &read.List[i]
		if host, ok := runs[e.Target]; ok {
			e.Gateway, e.Sessions = host, "/"+host+"/sessions?project="+url.QueryEscape(e.Target)
		}
	}
	return read
}

func (p *Portal) apiEndpoints(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, p.withGateways(r.Context(), p.endpoints(r.Context())))
}

func (p *Portal) endpointsPage(w http.ResponseWriter, r *http.Request) {
	read := p.withGateways(r.Context(), p.endpoints(r.Context()))
	q := r.URL.Query()
	profile, state := q.Get("profile"), q.Get("state")
	var profiles []string
	var shown []Endpoint
	down := 0
	for _, e := range read.List {
		if !e.Up {
			down++
		}
		if e.Profile != "" && !slices.Contains(profiles, e.Profile) {
			profiles = append(profiles, e.Profile)
		}
		if (profile == "" || e.Profile == profile) && (state == "" || (state == "up") == e.Up) {
			shown = append(shown, e)
		}
	}
	slices.Sort(profiles)
	p.render(w, r, http.StatusOK, "endpoints", "Endpoints", "endpoints", map[string]any{
		"Read": read, "Shown": shown, "Profiles": profiles, "Profile": profile, "State": state,
		"Calls": p.cfg.Endpoints.CallsQuery != "", "Errors": p.cfg.Endpoints.ErrorsQuery != "", "Down": down,
	})
}

// endpointNeeds are the overview's items for the endpoints: each one down, or the metrics store when it fails.
func (p *Portal) endpointNeeds(ctx context.Context) []need {
	if p.cfg.Endpoints == nil {
		return nil
	}
	read := p.endpoints(ctx)
	if read.Err != "" {
		return []need{{Tone: "warn", Label: "Metrics", Title: "The Endpoints page has no data", Text: read.Err + ".", Link: "/endpoints", LinkText: "Endpoints"}}
	}
	var needs []need
	for _, e := range read.List {
		if !e.Up {
			needs = append(needs, need{Tone: "danger", Label: "Down", Title: "Endpoint " + e.Target + " is down", Text: "The probe gets no answer.", Link: "/endpoints?state=down", LinkText: "Endpoints"})
		}
	}
	return needs
}

func (p *Portal) endpointRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/v1/endpoints", p.apiEndpoints)
	m.HandleFunc("GET /endpoints", p.endpointsPage)
}
