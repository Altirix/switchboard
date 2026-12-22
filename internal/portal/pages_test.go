package portal

import (
	"net/http"
	"regexp"
	"strings"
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
		"/static/theme.css":   {"#475569"},
		"/static/portal.js":   {"EventSource"},
	} {
		contains(t, e.get(path, http.StatusOK), want...)
	}
	contains(t, e.get("/local/nothing", http.StatusNotFound), "Not found")
	e.get("/static/missing.css", http.StatusNotFound)
}

// The nav links each page that the host's kinds give content, and each of its links opens a page.
func TestEveryNavLinkOpensAPage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	body := e.get("/", http.StatusOK)
	_, nav, _ := strings.Cut(body, `<h2 class="nav-group sr-only">Host`)
	nav, _, _ = strings.Cut(nav, "</nav>")
	links := regexp.MustCompile(`href="(/local/[a-z]+)"`).FindAllStringSubmatch(nav, -1)

	for _, page := range []string{"samples", "units", "changes", "branches", "evidence", "views"} {
		contains(t, nav, `href="/local/`+page+`"`)
	}
	for _, link := range links {
		e.get(link[1], http.StatusOK)
	}
}
