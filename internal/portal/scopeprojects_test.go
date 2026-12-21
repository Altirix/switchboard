package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTheScopesFollowAProjectWhenTheOwnerLeaves(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequestWithContext(gone, http.MethodDelete, "/api/v1/projects/app", nil)
	e.addProject("app", "code")

	if _, problem := e.portal.projectScope(r, "local", "app"); problem != "" {
		t.Fatalf("a new project has no scope: %s", problem)
	}
	e.portal.projectGone(r, "local", "app")

	if sc, err := e.portal.scopes.Get("app"); err == nil {
		t.Errorf("the key of the removed project still has the scope %+v: it would open a new project of that name", sc)
	}
}
