package portal

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestARefusedAddThroughTheHubsFormShowsThePeersFormAgain(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)

	page := hub.peerForm("/rea/projects", url.Values{"name": {"hw"}, "kind": {"none"}, "repo": {"git@x:y/hw.git"}, "memoryMax": {"3G"}})

	if page.StatusCode != http.StatusBadRequest {
		t.Errorf("a refused add = %d, want 400", page.StatusCode)
	}
	contains(t, page.Body, "<h1>New project</h1>", `value="hw"`, `value="git@x:y/hw.git"`, `value="3G"`, "none", `action="/rea/projects"`)
	if csp := page.Header.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'self'") {
		t.Errorf("the form has the policy %q", csp)
	}
}

func TestTheHubChecksItsOwnFormFieldsBeforeItCallsThePeer(t *testing.T) {
	t.Parallel()
	asked := 0
	hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			asked++
		}
		hostileAnswer(pageType, `{"status":200,"name":"newproject","host":"rea","data":{"Kinds":[]}}`)(w, r)
	})

	page := hub.peerForm("/rea/projects", url.Values{"name": {"hw"}, "kind": {"code"}, "memoryMax": {"lots"}})

	if page.StatusCode != http.StatusBadRequest || asked != 0 {
		t.Errorf("a bad memory field = %d, the peer asked %d times", page.StatusCode, asked)
	}
	contains(t, page.Body, "<h1>New project</h1>", "memory per session")
}

func TestAPeerThatFailsAnAddGivesNoScope(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status int
		body   string
		want   int
		text   string
	}{
		"a refusal":         {http.StatusConflict, `{"error":"a project with this name exists"}`, http.StatusConflict, "a project with this name exists"},
		"a bare refusal":    {http.StatusForbidden, `no`, http.StatusForbidden, "host rea answered HTTP 403"},
		"an empty error":    {http.StatusConflict, `{"error":""}`, http.StatusConflict, "host rea answered HTTP 409"},
		"a bad request":     {http.StatusBadRequest, `{"error":"bad"}`, http.StatusBadRequest, "bad"},
		"a server error":    {http.StatusInternalServerError, `{"error":"disk"}`, http.StatusBadGateway, "disk"},
		"a bad name":        {http.StatusCreated, `{"name":"../x"}`, http.StatusBadGateway, "not valid"},
		"an answer of junk": {http.StatusCreated, `{`, http.StatusBadGateway, "is not valid"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hub := fakePeerHub(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			})

			got, body := hub.api(http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)

			if got != c.want {
				t.Errorf("add = %d, want %d", got, c.want)
			}
			contains(t, body, c.text)
			if scopes := hub.get("/api/v1/scopes", http.StatusOK); scopes != "[]\n" {
				t.Errorf("the hub made a scope: %s", scopes)
			}
		})
	}
}

func TestAPeerThatDoesNotAnswerAnAddGives502(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, rea := hubAndPeer(t, token, token)
	rea.web.Close()

	hub.apiTo(http.StatusBadGateway, http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)
	form := hub.peerForm("/rea/projects", url.Values{"name": {"fw"}, "kind": {"code"}})

	if form.StatusCode != http.StatusBadGateway || !strings.Contains(form.Body, "refused the project") {
		t.Errorf("a form to a peer that does not answer = %d %s", form.StatusCode, form.Body)
	}
}

func TestARemoveThroughTheHubFollowsThePeersAnswer(t *testing.T) {
	t.Parallel()
	token := hubToken(t, "a-hub-token-of-enough-characters")
	hub, _ := hubAndPeer(t, token, token)
	hub.apiTo(http.StatusCreated, http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)

	refused := hub.peerForm("/rea/projects/gw/remove", url.Values{"confirm": {"gw"}})
	hub.apiTo(http.StatusBadRequest, http.MethodDelete, "/rea/api/v1/projects/gw", "")
	removed := hub.peerForm("/rea/projects/fw/remove", url.Values{"confirm": {"fw"}})

	if loc := refused.Header.Get("Location"); loc != "/rea/projects/gw?msg=refused" {
		t.Errorf("a refused remove goes to %q", loc)
	}
	if loc := removed.Header.Get("Location"); loc != "/rea/projects?msg=removed" {
		t.Errorf("a remove goes to %q", loc)
	}
	hub.get("/api/v1/scopes/fw", http.StatusNotFound)
}

func TestTheHubSendsThePeerJSONOnlyWithABody(t *testing.T) {
	t.Parallel()
	types := map[string]string{}
	hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		types[r.Method] = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusBadRequest)
	})

	hub.api(http.MethodPost, "/rea/api/v1/projects", `{"name":"fw","kind":"code"}`)
	hub.api(http.MethodDelete, "/rea/api/v1/projects/fw", "")

	if types[http.MethodPost] != "application/json" || types[http.MethodDelete] != "" {
		t.Errorf("content types = %v", types)
	}
}

func TestARefusedFormOfAPeerWithoutItsFormShowsTheReason(t *testing.T) {
	t.Parallel()
	hub := fakePeerHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"a project with this name exists"}`))
			return
		}
		hostileAnswer(pageType, `{"status":200,"name":"notfound","host":"rea","data":"gone"}`)(w, r)
	})

	page := hub.peerForm("/rea/projects", url.Values{"name": {"fw"}, "kind": {"code"}})

	if page.StatusCode != http.StatusConflict {
		t.Errorf("a refused form = %d", page.StatusCode)
	}
	contains(t, page.Body, "Host rea refused the project: a project with this name exists")
}
