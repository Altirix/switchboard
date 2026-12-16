package portal

import (
	"net/http"
	"testing"
)

func TestEveryPageRenders(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	for path, want := range map[string][]string{
		"/":                   {"Overview", "Nothing needs you.", "app"},
		"/local/sessions":     {"Sessions", "No sessions."},
		"/local/projects":     {"Projects", "app", "New project"},
		"/local/projects/new": {"New project", "code", "flaky"},
		"/local/projects/app": {"https://edge.example/lab/app/mcp", "Remove"},
		"/local/kinds":        {"Managed by Nix", "notes", "/notes/mcp"},
		"/local/audit":        {"Audit"},
		"/local/samples":      {"Samples · app", "No samples. Upload one to start."},
		"/static/portal.css":  {"--accent"},
		"/static/theme.css":   {"#4338CA"},
		"/static/portal.js":   {"EventSource"},
	} {
		contains(t, e.get(path, http.StatusOK), want...)
	}
	contains(t, e.get("/local/nothing", http.StatusNotFound), "Not found")
	e.get("/static/missing.css", http.StatusNotFound)
}
