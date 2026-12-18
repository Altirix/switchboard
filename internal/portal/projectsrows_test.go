package portal

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// relayReports posts reports to the gateway as the relay would.
func relayReports(t *testing.T, e *env, bodies ...string) {
	t.Helper()
	api, err := e.srv.NewRelayAPI()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(api)
	defer ts.Close()
	secret, err := os.ReadFile(e.cfg.Relay.SecretFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range bodies {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/reports", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(secret)))
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("report %s: %d", body, resp.StatusCode)
		}
	}
}

// rowOf gives the table row of a project on the Projects page.
func rowOf(t *testing.T, e *env, project string) string {
	t.Helper()
	page := e.get("/local/projects", http.StatusOK)
	start := strings.Index(page, `href="/local/projects/`+project+`"`)
	if start < 0 {
		t.Fatalf("no row of %s", project)
	}
	end := strings.Index(page[start:], "</tr>")
	return page[start : start+end]
}

func TestTheProjectsPageShowsTheRelaysState(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		reports []string
		want    []string
	}{
		"before a report": {nil, []string{"Waiting"}},
		"fetched":         {[]string{`{"type":"synced","project":"app","commit":"abc"}`}, []string{`class="status tone-ok"`, " OK</span>", "<time datetime="}},
		"a failed fetch":  {[]string{`{"type":"synced","project":"app","detail":"failed: no route"}`}, []string{`title="failed: no route"`, "fetch failed"}},
		"refused pushes": {[]string{
			`{"type":"push_refused","project":"app","branch":"agent/x","commit":"c"}`,
			`{"type":"push_refused","project":"app","branch":"agent/y","commit":"d"}`,
		}, []string{"2 pushes failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := newEnv(t)
			e.addProject("app", "flaky")

			// Act
			relayReports(t, e, c.reports...)

			// Assert
			contains(t, rowOf(t, e, "app"), c.want...)
		})
	}
}

func TestTheProjectsPageCountsTheBuiltCaches(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("fw", "re")
	e.addProject("app", "code")

	// Act
	upload(t, e, "fw", "a.bin", "one")
	upload(t, e, "fw", "b.bin", "two")
	e.portal.opt.Cache.Wait()

	// Assert
	contains(t, rowOf(t, e, "fw"), "2 built")
	if row := rowOf(t, e, "app"); strings.Contains(row, "built") || strings.Contains(row, "Waiting") {
		t.Errorf("a kind with no cache and no relay shows their state: %s", row)
	}
}

func TestTheProjectsPageShowsWhenAProjectWasAdded(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)

	// Act
	e.addProject("app", "code")

	// Assert
	contains(t, rowOf(t, e, "app"), `<td data-label="Added"><time datetime="`)
}

func TestTheSamplesPageShowsEachCache(t *testing.T) {
	t.Parallel()
	// Arrange: the build of re's cache runs on upload.
	e := newEnv(t)
	e.addProject("fw", "re")
	e.addProject("app", "code")
	upload(t, e, "fw", "a.bin", "one")
	upload(t, e, "app", "b.bin", "two")
	e.portal.opt.Cache.Wait()

	// Act
	built := e.get("/local/samples?project=fw", http.StatusOK)
	none := e.get("/local/samples?project=app", http.StatusOK)

	// Assert
	contains(t, built, `<th scope="col">Cache</th>`, " Built</span>")
	contains(t, none, `<td data-label="Cache">-</td>`)
}
