package portal

import (
	"context"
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

// samples joins samples into one vector.
func samples(s ...string) string { return strings.Join(s, ",") }

func endpointsEnv(t *testing.T, metrics string, calls bool) *env {
	t.Helper()
	return newEnvWith(t, func(c *gateway.PortalListener) {
		c.Endpoints = &gateway.PortalEndpoints{MetricsURL: metrics, DashboardURL: "https://dash.example/d?var-target={target}"}
		if calls {
			c.Endpoints.CallsQuery, c.Endpoints.ErrorsQuery = "calls", "errors"
		}
	})
}

// endpointsOf is an env whose metrics store answers the up query with up, and every other query with nothing.
func endpointsOf(t *testing.T, up string) *env {
	t.Helper()
	metrics, _ := fakeMetrics(t, map[string]string{metricUp: up, metricTools: "", metricSeconds: ""})
	return endpointsEnv(t, metrics.URL, false)
}

// row is the table row of one target on the Endpoints page.
func row(t *testing.T, page, target string) string {
	t.Helper()
	start := strings.Index(page, `class="mono">`+target+`<`)
	if start < 0 {
		t.Fatalf("no row for %s", target)
	}
	end := strings.Index(page[start:], "</tr>")
	return page[start : start+end]
}

func TestTheEndpointsPageListsDownEndpointsFirst(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, samples(sample(`"target":"fetch"`, "1"), sample(`"target":"jlcpcb"`, "0")))

	page := e.get("/endpoints", http.StatusOK)

	if strings.Index(page, ">jlcpcb<") > strings.Index(page, ">fetch<") {
		t.Error("an endpoint that is down must come first")
	}
}

func TestTheEndpointsPageShowsTheProbeValues(t *testing.T) {
	t.Parallel()
	metrics, _ := fakeMetrics(t, map[string]string{
		metricUp:      sample(`"target":"fetch"`, "1"),
		metricTools:   sample(`"target":"fetch"`, "7"),
		metricSeconds: sample(`"target":"fetch"`, "0.21"),
		"calls":       sample(`"target":"fetch"`, "42"),
		"errors":      sample(`"target":"fetch"`, "3"),
	})
	e := endpointsEnv(t, metrics.URL, true)

	fetch := row(t, e.get("/endpoints", http.StatusOK), "fetch")

	contains(t, fetch, `data-label="Tools">7<`, `data-label="Probe">0.2 s<`, `data-label="Calls/h">42<`, `data-label="Errors/h">3<`)
}

func TestAnEndpointWithNoValuesShowsNone(t *testing.T) {
	t.Parallel()
	metrics, _ := fakeMetrics(t, map[string]string{metricUp: sample(`"target":"jlcpcb"`, "0"), metricTools: "", metricSeconds: "", "calls": "", "errors": ""})
	e := endpointsEnv(t, metrics.URL, true)

	jlcpcb := row(t, e.get("/endpoints", http.StatusOK), "jlcpcb")

	contains(t, jlcpcb, `data-label="Tools">-<`, `data-label="Probe">-<`, `data-label="Calls/h">-<`, `data-label="Errors/h">-<`)
}

func TestAValueForAnUnknownTargetAddsNoRow(t *testing.T) {
	t.Parallel()
	metrics, _ := fakeMetrics(t, map[string]string{
		metricUp: samples(sample(`"target":"fetch"`, "1"), sample(`"job":"x"`, "1")), metricTools: sample(`"target":"gone"`, "3"), metricSeconds: "",
	})
	e := endpointsEnv(t, metrics.URL, false)

	page := e.get("/endpoints", http.StatusOK)

	if strings.Contains(page, ">gone<") || strings.Count(page, `data-label="Target"`) != 1 {
		t.Error("only a series of the up metric with a target is a row")
	}
}

func TestAnEndpointLinksToItsDashboard(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"fetch"`, "1"))

	page := e.get("/endpoints", http.StatusOK)

	contains(t, page, `href="https://dash.example/d?var-target=fetch"`)
}

func TestAnEndpointLinksToTheSessionsThatThisGatewayRuns(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		target string
		linked bool
	}{
		"a project":              {"app", true},
		"a kind without project": {"notes", true},
		"a kind with projects":   {"code", false},
		"another host's target":  {"fetch", false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := endpointsOf(t, sample(`"target":"`+c.target+`"`, "1"))
			e.addProject("app", "code")

			links := row(t, e.get("/endpoints", http.StatusOK), c.target)

			if got := strings.Contains(links, `href="/local/sessions?project=`+c.target+`"`); got != c.linked {
				t.Errorf("sessions link = %v, want %v", got, c.linked)
			}
		})
	}
}

func TestTheStateFilterShowsOnlyThatState(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, samples(sample(`"target":"fetch"`, "1"), sample(`"target":"jlcpcb"`, "0")))

	down := e.get("/endpoints?state=down", http.StatusOK)

	if strings.Contains(down, ">fetch<") || !strings.Contains(down, ">jlcpcb<") {
		t.Error("state=down shows the endpoints that are down only")
	}
}

func TestTheProfileFilterShowsOnlyThatProfile(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, samples(sample(`"target":"fetch","profile":"web"`, "1"), sample(`"target":"app","profile":"hw"`, "1")))

	hw := e.get("/endpoints?profile=hw", http.StatusOK)

	if strings.Contains(hw, ">fetch<") || !strings.Contains(hw, ">app<") {
		t.Error("profile=hw shows the hw endpoints only")
	}
}

func TestTheProfileFilterOffersEachProfileOnce(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, samples(sample(`"target":"a","profile":"hw"`, "1"), sample(`"target":"b","profile":"hw"`, "1"),
		sample(`"target":"c","profile":"web"`, "1"), sample(`"target":"d"`, "1")))

	page := e.get("/endpoints", http.StatusOK)

	if strings.Count(page, ">Profile: hw<") != 1 || strings.Count(page, ">Profile: web<") != 1 || strings.Contains(page, ">Profile: <") {
		t.Error("the profile list names each profile once, and no empty profile")
	}
}

func TestTheOverviewListsADownEndpoint(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"jlcpcb"`, "0"))

	overview := e.get("/", http.StatusOK)

	contains(t, overview, "Endpoint jlcpcb is down", `href="/endpoints"`)
}

func TestTheEndpointsAPIGivesEachEndpoint(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"jlcpcb"`, "0"))

	body := e.get("/api/v1/endpoints", http.StatusOK)

	contains(t, body, `"target":"jlcpcb"`, `"up":false`)
}

func TestTheEndpointsPageKeepsItsReadForTheTTL(t *testing.T) {
	t.Parallel()
	metrics, queries := fakeMetrics(t, map[string]string{metricUp: sample(`"target":"fetch"`, "1"), metricTools: "", metricSeconds: ""})
	e := endpointsEnv(t, metrics.URL, false)
	e.get("/endpoints", http.StatusOK)
	first := queries.Load()

	e.get("/endpoints?state=down", http.StatusOK)

	if got := queries.Load(); got != first {
		t.Errorf("a second page within the TTL made %d more queries", got-first)
	}
}

func TestTheEndpointsPageReadsAgainOnceTheTTLHasPassed(t *testing.T) {
	t.Parallel()
	metrics, queries := fakeMetrics(t, map[string]string{metricUp: sample(`"target":"fetch"`, "1"), metricTools: "", metricSeconds: ""})
	e := endpointsEnv(t, metrics.URL, false)
	e.get("/endpoints", http.StatusOK)
	first := queries.Load()
	e.portal.endpointsCache.last.At = e.portal.endpointsCache.last.At.Add(-endpointsTTL)

	e.get("/endpoints", http.StatusOK)

	if got := queries.Load(); got != 2*first {
		t.Errorf("queries = %d, want %d: a read older than the TTL is read again", got, 2*first)
	}
}

func TestTheEndpointsPageSaysWhyItHasNoData(t *testing.T) {
	t.Parallel()
	// A server that drops each connection with no answer. A closed server's port can go to another test's server.
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(gone.Close)
	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
	t.Cleanup(html.Close)
	matrix := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
	}))
	t.Cleanup(matrix.Close)
	refused, _ := fakeMetrics(t, map[string]string{metricUp: sample(`"target":"fetch"`, "1")})
	cases := map[string]struct {
		url   string
		calls bool
		want  string
	}{
		"not reachable":   {gone.URL, false, "not reachable"},
		"not a result":    {html.URL, false, "not a query result"},
		"not a vector":    {matrix.URL, false, "not a vector"},
		"a query refused": {refused.URL, true, "refused the query"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := endpointsEnv(t, c.url, c.calls)

			page := e.get("/endpoints", http.StatusOK)

			contains(t, page, "No data.", c.want)
		})
	}
}

func TestTheOverviewSaysWhenTheEndpointsPageHasNoData(t *testing.T) {
	t.Parallel()
	refused, _ := fakeMetrics(t, map[string]string{metricUp: sample(`"target":"fetch"`, "1")})
	e := endpointsEnv(t, refused.URL, true)

	overview := e.get("/", http.StatusOK)

	contains(t, overview, "The Endpoints page has no data")
}

func TestAnEmptyMetricsStoreShowsNoEndpoints(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, "")

	page := e.get("/endpoints", http.StatusOK)

	contains(t, page, "No endpoints.")
}

func TestWithoutACallsQueryThereIsNoCallsColumn(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"fetch"`, "1"))

	page := e.get("/endpoints", http.StatusOK)

	if strings.Contains(page, "Calls/h") || strings.Contains(page, "Errors/h") {
		t.Error("no calls or errors query, no such column")
	}
}

func TestWithoutAMetricsStoreThereIsNoEndpointsPage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	e.get("/endpoints", http.StatusNotFound)
}

func TestWithoutAMetricsStoreTheNavHasNoEndpointsLink(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	overview := e.get("/", http.StatusOK)

	if strings.Contains(overview, `href="/endpoints"`) {
		t.Error("no metrics store, no Endpoints link")
	}
}

func TestAViewerWhoLeavesDoesNotSpoilTheEndpointsOfTheNext(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"fetch"`, "1"))
	gone, cancel := context.WithCancel(t.Context())
	cancel()

	e.portal.endpoints(gone)

	if read := e.portal.endpoints(t.Context()); read.Err != "" || len(read.List) != 1 {
		t.Errorf("the next viewer got %+v, want the one endpoint", read)
	}
}
