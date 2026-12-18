package portal

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestANewProjectTakesItsMemoryPerSession(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newBareEnvWith(t, limitedRunner, limitedKinds)

	// Act
	status, _ := e.form("/local/projects", url.Values{"name": {"app"}, "kind": {"notes"}, "memoryMax": {"512M"}})

	// Assert
	if status >= http.StatusBadRequest {
		t.Fatalf("POST /local/projects = %d", status)
	}
	if got := e.srv.Projects(); len(got) != 1 || got[0].MemoryMax != 512<<20 {
		t.Fatalf("projects = %+v", got)
	}
	contains(t, e.get("/local/projects/app", http.StatusOK), "<dt>Memory per session</dt><dd>512M</dd>", `name="memoryMax" value="512M"`)
}

func TestTheProjectFormsSayTheKindsLimits(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newBareEnvWith(t, limitedRunner, limitedKinds)
	e.addProject("app", "notes")

	// Act
	created := e.get("/local/projects/new", http.StatusOK)
	details := e.get("/local/projects/app", http.StatusOK)

	// Assert
	for _, body := range []string{created, details} {
		contains(t, body, `<label for="mem">Memory per session</label>`, "The kind allows up to 3 sessions and 1G per session.")
	}
	contains(t, details, "<dt>Memory per session</dt><dd>1G, the kind's</dd>")
}

func TestAKindWithoutTheRunnerHasNoMemoryToSet(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")

	// Act
	created, details := e.get("/local/projects/new", http.StatusOK), e.get("/local/projects/app", http.StatusOK)

	// Assert
	for _, body := range []string{created, details} {
		contains(t, body, `aria-describedby="caps-hint" disabled>`, "without the runner, so it sets no memory per session.")
	}
	if strings.Contains(details, "<dt>Memory per session</dt>") {
		t.Error("a project with no runner shows a memory per session")
	}
}

func TestAProjectFormRefusesABadMemory(t *testing.T) {
	t.Parallel()
	for name, memory := range map[string]string{"not a size": "lots", "over the cap": "2G"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := newBareEnvWith(t, limitedRunner, limitedKinds)
			e.addProject("app", "notes")
			form := func(path string, v url.Values) reply {
				v.Set("csrf", e.portal.token(e.user))
				return e.do(http.MethodPost, path, strings.NewReader(v.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": e.web.URL})
			}

			// Act
			created := form("/local/projects", url.Values{"name": {"other"}, "kind": {"notes"}, "memoryMax": {memory}})
			changed := form("/local/projects/app/edit", url.Values{"memoryMax": {memory}})

			// Assert
			for _, r := range []reply{created, changed} {
				if r.StatusCode != http.StatusBadRequest || !strings.Contains(r.Body, "memory") || !strings.Contains(r.Body, `value="`+memory+`"`) {
					t.Errorf("status = %d, want 400 with the reason and the typed value", r.StatusCode)
				}
			}
			if ps := e.srv.Projects(); len(ps) != 1 || ps[0].MemoryMax != 0 {
				t.Errorf("a refused form changed the projects: %+v", ps)
			}
		})
	}
}
