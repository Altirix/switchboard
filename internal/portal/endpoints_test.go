package portal

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// fakeMetrics answers instant queries with a fixed vector for each query, and counts the queries.
func fakeMetrics(t *testing.T, answers map[string]string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		result, ok := answers[r.URL.Query().Get("query")]
		if !ok {
			_, _ = w.Write([]byte(`{"status":"error","error":"unknown query"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[` + result + `]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func sample(labels, value string) string {
	return `{"metric":{` + labels + `},"value":[1700000000,"` + value + `"]}`
}

func endpointsEnv(t *testing.T, metrics string, calls bool) *env {
	t.Helper()
	return newEnvWith(t, func(c *gateway.PortalListener) {
		c.Endpoints = &gateway.PortalEndpoints{MetricsURL: metrics, DashboardURL: "https://dash.example/d?var-target={target}"}
		if calls {
			c.Endpoints.CallsQuery, c.Endpoints.ErrorsQuery = "calls", "errors"
		}
	})
}

func TestEndpoints(t *testing.T) {
	t.Parallel()
	metrics, queries := fakeMetrics(t, map[string]string{
		metricUp: sample(`"target":"fetch","profile":"web"`, "1") + "," + sample(`"target":"app","profile":"hw"`, "1") + "," +
			sample(`"target":"jlcpcb","profile":"hw"`, "0") + "," + sample(`"job":"x"`, "1"),
		metricTools:   sample(`"target":"fetch"`, "1") + "," + sample(`"target":"app"`, "48") + "," + sample(`"target":"gone"`, "3"),
		metricSeconds: sample(`"target":"fetch"`, "0.21"),
		"calls":       sample(`"target":"fetch"`, "42"),
		"errors":      sample(`"target":"fetch"`, "NaN-ish"),
	})
	e := endpointsEnv(t, metrics.URL, true)
	e.addProject("app", "code")

	page := e.get("/endpoints", http.StatusOK)
	contains(t, page, "<h1>Endpoints</h1>", "Calls/h", "Errors/h", `href="https://dash.example/d?var-target=fetch"`, `href="/local/sessions?project=app"`, "0.2 s", ">48<", ">42<")
	if strings.Index(page, "jlcpcb") > strings.Index(page, "fetch") {
		t.Error("an endpoint that is down must come first")
	}
	if got := queries.Load(); got != 5 {
		t.Errorf("queries = %d, want 5", got)
	}
	e.get("/endpoints?state=down&profile=hw", http.StatusOK)
	if got := queries.Load(); got != 5 {
		t.Errorf("a second page within the TTL queried again: %d", got)
	}
	down := e.get("/endpoints?state=down", http.StatusOK)
	if strings.Contains(down, ">fetch<") || !strings.Contains(down, ">jlcpcb<") {
		t.Error("the state filter")
	}
	if hw := e.get("/endpoints?profile=hw", http.StatusOK); strings.Contains(hw, ">fetch<") {
		t.Error("the profile filter")
	}
	contains(t, e.get("/", http.StatusOK), "Endpoint jlcpcb is down", `href="/endpoints"`)
	contains(t, e.get("/api/v1/endpoints", http.StatusOK), `"target":"jlcpcb"`, `"up":false`)

	// After the TTL, the portal reads again.
	e.portal.endpointsCache.last.At = e.portal.endpointsCache.last.At.Add(-2 * endpointsTTL)
	e.get("/endpoints", http.StatusOK)
	if got := queries.Load(); got != 10 {
		t.Errorf("queries after the TTL = %d, want 10", got)
	}
}

func TestEndpointsErrors(t *testing.T) {
	t.Parallel()
	metrics, _ := fakeMetrics(t, map[string]string{metricUp: sample(`"target":"fetch"`, "1")})
	// The calls query fails: the page says why and the overview lists it.
	e := endpointsEnv(t, metrics.URL, true)
	contains(t, e.get("/endpoints", http.StatusOK), "No data.", "refused the query")
	contains(t, e.get("/", http.StatusOK), "The Endpoints page has no data")

	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	contains(t, endpointsEnv(t, gone.URL, false).get("/endpoints", http.StatusOK), "not reachable")

	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
	t.Cleanup(html.Close)
	contains(t, endpointsEnv(t, html.URL, false).get("/endpoints", http.StatusOK), "not a query result")

	matrix := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
	}))
	t.Cleanup(matrix.Close)
	contains(t, endpointsEnv(t, matrix.URL, false).get("/endpoints", http.StatusOK), "not a vector")

	empty, _ := fakeMetrics(t, map[string]string{metricUp: "", metricTools: "", metricSeconds: ""})
	page := endpointsEnv(t, empty.URL, false).get("/endpoints", http.StatusOK)
	contains(t, page, "No endpoints.")
	if strings.Contains(page, "Calls/h") {
		t.Error("no calls query, no calls column")
	}
}

func TestNoEndpointsPage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.get("/endpoints", http.StatusNotFound)
	if strings.Contains(e.get("/", http.StatusOK), `href="/endpoints"`) {
		t.Error("no metrics store, no Endpoints link")
	}
}
