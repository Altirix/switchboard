package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// asGone sends a change through the API as an owner whose browser has gone already, and gives the status.
func (e *env) asGone(method, path, body string) int {
	e.t.Helper()
	gone, cancel := context.WithCancel(e.t.Context())
	cancel()
	r := httptest.NewRequestWithContext(gone, method, path, strings.NewReader(body))
	r.RemoteAddr, r.Host = "127.0.0.1:1", "localhost"
	r.Header.Set(HeaderUser, e.user)
	r.Header.Set(HeaderRequest, "1")
	w := httptest.NewRecorder()
	e.portal.ServeHTTP(w, r)
	return w.Code
}

func TestAChangeGoesOnToItsEndWhenTheOwnerLeaves(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)

	added := e.asGone(http.MethodPost, "/api/v1/projects", `{"name":"app","kind":"code"}`)

	if _, err := e.portal.scopes.Get("app"); added != http.StatusCreated || err != nil {
		t.Fatalf("add = %d, and the scope of the new project: %v", added, err)
	}

	removed := e.asGone(http.MethodDelete, "/api/v1/projects/app", "")

	if sc, err := e.portal.scopes.Get("app"); removed != http.StatusNoContent || err == nil {
		t.Errorf("remove = %d, and the key still has the scope %+v: it would open a new project of that name", removed, sc)
	}
}

func TestTheGatewayLearnsAScopeChangeWhenTheOwnerLeaves(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	if err := e.portal.scopes.Remove(t.Context(), "app"); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()

	e.portal.pushHeld(gone)

	if held := e.srv.HeldScopes()["app"]; len(held) != 0 {
		t.Errorf("the gateway still lets the removed scope %q open the project", held)
	}
}

func TestAScopeChangeGoesToAllPeersAtTheSameTime(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	both := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			if asked.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write([]byte(`{"projects":[{"name":"fw","kind":"code"}]}`))
	})
	one, two := httptest.NewServer(h), httptest.NewServer(h)
	t.Cleanup(one.Close)
	t.Cleanup(two.Close)
	hub := newEnvWith(t, func(c *gateway.PortalListener) {
		token := hubToken(t, "a-hub-token-of-enough-characters")
		kinds := map[string]gateway.PeerKind{"code": {}}
		c.Peers = map[string]gateway.PortalPeer{
			"one": {URL: one.URL, TokenFile: token, Kinds: kinds}, "two": {URL: two.URL, TokenFile: token, Kinds: kinds},
		}
	})
	hub.portal.PollPeers(t.Context())

	hub.newScope(`{"name":"s","members":[{"host":"one","project":"fw"},{"host":"two","project":"fw"}]}`)

	for name, pe := range hub.portal.peers() {
		if len(pe.info.Scopes["fw"]) != 1 {
			t.Errorf("peer %s did not get the scope: %v", name, pe.info.Scopes)
		}
	}
}

func TestAKeyThatCouldNotBeStoppedIsNotSaidToBeGone(t *testing.T) {
	t.Parallel()
	e := scopeEnvWith(t, testProfiles)
	e.newProject("app", "code")
	e.formTo("/scopes?msg=not-found", "/scopes/none/remove", url.Values{"confirm": {"none"}})
	// A closed store makes the save fail.
	if err := e.srv.State().Close(); err != nil {
		t.Fatal(err)
	}

	e.formTo("/scopes?msg=refused", "/scopes/app/remove", url.Values{"confirm": {"app"}})
	e.formTo("/scopes?msg=refused", "/scopes/app/rotate", url.Values{"confirm": {"app"}})
}
