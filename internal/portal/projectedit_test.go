package portal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/sshkey"
)

func TestAProjectChangesThroughTheAPI(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	if _, err := e.srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "code", Repo: "git@example.com:o/old.git"}); err != nil {
		t.Fatal(err)
	}

	// Act: the body has the name and the kind as GET gives them.
	status, body := e.api(http.MethodPatch, "/api/v1/projects/app", `{"name":"app","kind":"code","repo":"git@example.com:o/new.git","baseBranch":"develop","protected":["release"],"maxSessions":1}`)

	// Assert
	var got ProjectInfo
	if err := json.Unmarshal([]byte(body), &got); status != http.StatusOK || err != nil ||
		got.Repo != "git@example.com:o/new.git" || got.BaseBranch != "develop" || got.MaxSessions != 1 || got.MCPAddress != "https://edge.example/lab/app/mcp" {
		t.Errorf("update = %d %s", status, body)
	}
}

func TestAProjectChangeIsInTheAuditWithTheChangedFields(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")

	// Act
	e.apiTo(http.StatusOK, http.MethodPatch, "/api/v1/projects/app", `{"repo":"git@example.com:o/app.git","maxSessions":1}`)

	// Assert
	audit := e.get("/api/v1/audit?action=project.update", http.StatusOK)
	if !strings.Contains(audit, `"detail":"repo, maxSessions"`) || !strings.Contains(audit, `"actor":"owner"`) {
		t.Errorf("audit = %s", audit)
	}
}

func TestARefusedProjectChangeGivesItsStatus(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		project, body string
		want          int
	}{
		"a new name":            {"app", `{"name":"other"}`, http.StatusBadRequest},
		"a new kind":            {"app", `{"kind":"re"}`, http.StatusBadRequest},
		"a bad base branch":     {"app", `{"baseBranch":"a..b"}`, http.StatusBadRequest},
		"an unknown field":      {"app", `{"nope":1}`, http.StatusBadRequest},
		"a kind's own project":  {"notes", `{"repo":"x"}`, http.StatusBadRequest},
		"no such project":       {"nothing", `{"repo":"x"}`, http.StatusNotFound},
		"a repo while it works": {"busy", `{"repo":"git@example.com:o/new.git"}`, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange: busy has a live session.
			e := newEnv(t)
			e.addProject("app", "code")
			e.addProject("busy", "code")
			e.mcp.Open("busy", "")

			// Act
			status, body := e.api(http.MethodPatch, "/api/v1/projects/"+c.project, c.body)

			// Assert
			if status != c.want || !strings.Contains(body, `"error"`) {
				t.Errorf("status = %d %s, want %d", status, body, c.want)
			}
		})
	}
}

func TestAProjectChangesThroughItsPage(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")

	// Act
	e.formTo("/local/projects/app?msg=updated", "/local/projects/app/edit",
		url.Values{"repo": {" git@example.com:o/app.git "}, "baseBranch": {"trunk"}, "protected": {"release, hotfix"}, "maxSessions": {"1"}})

	// Assert
	contains(t, e.get("/local/projects/app?msg=updated", http.StatusOK), "The project was changed.", "git@example.com:o/app.git", "trunk", "release, hotfix", "0 of 1")
}

func TestAnEmptySessionFieldGivesTheKindsLimit(t *testing.T) {
	t.Parallel()
	// Arrange: the kind code allows 2 sessions.
	e := newEnv(t)
	if _, err := e.srv.AddProject(t.Context(), gateway.Project{Name: "app", Kind: "code", MaxSessions: 1}); err != nil {
		t.Fatal(err)
	}

	// Act
	e.formTo("/local/projects/app?msg=updated", "/local/projects/app/edit", url.Values{"maxSessions": {""}})

	// Assert
	contains(t, e.get("/local/projects/app", http.StatusOK), "0 of 2")
}

func TestARefusedChangeOnThePageKeepsTheTypedValuesAndSaysWhy(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")
	values := url.Values{"csrf": {e.portal.token("owner")}, "repo": {"git@example.com:o/typed.git"}, "baseBranch": {"a..b"}}

	// Act
	resp := e.do(http.MethodPost, "/local/projects/app/edit", strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})

	// Assert
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d", resp.StatusCode)
	}
	contains(t, resp.Body, "The project was not changed.", "a..b", `value="git@example.com:o/typed.git"`)
}

func TestAChangeOfAProjectThatIsGoneShowsNotFound(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	values := url.Values{"csrf": {e.portal.token("owner")}, "repo": {"x"}}

	// Act
	resp := e.do(http.MethodPost, "/local/projects/nothing/edit", strings.NewReader(values.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})

	// Assert
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(resp.Body, "That project does not exist.") {
		t.Errorf("status = %d", resp.StatusCode)
	}
}

func TestOnlyAProjectOfAKindWithProjectsHasTheEditForm(t *testing.T) {
	t.Parallel()
	for project, want := range map[string]bool{"app": true, "notes": false} {
		t.Run(project, func(t *testing.T) {
			t.Parallel()
			// Arrange: notes is the project of a kind without projects.
			e := newEnv(t)
			e.addProject("app", "code")

			// Act
			body := e.get("/local/projects/"+project, http.StatusOK)

			// Assert
			if got := strings.Contains(body, `action="/local/projects/`+project+`/edit"`); got != want {
				t.Errorf("edit form shown = %v, want %v", got, want)
			}
		})
	}
}

// relayEnv is the portal's env with the project fw, whose kind uses the relay, the relay API, and the key that the
// relay reported for fw.
func relayEnv(t *testing.T) (*env, *httptest.Server) {
	t.Helper()
	e := newEnv(t)
	if _, err := e.srv.AddProject(t.Context(), gateway.Project{Name: "fw", Kind: "flaky", Repo: "git@github.com:owner/fw.git"}); err != nil {
		t.Fatal(err)
	}
	relayAPI, err := e.srv.NewRelayAPI()
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(relayAPI)
	t.Cleanup(api.Close)
	e.relayReport(api, `{"type":"deploy_key","project":"fw","detail":"`+publicKey(t)+`"}`)
	return e, api
}

func publicKey(t *testing.T) string {
	t.Helper()
	_, pub, err := sshkey.Generate("switchboard-fw")
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestANewDeployKeyIsAskedThroughTheAPI(t *testing.T) {
	t.Parallel()
	// Arrange
	e, _ := relayEnv(t)

	// Act
	status, body := e.api(http.MethodPost, "/api/v1/projects/fw/deploy-key/rotate", "")

	// Assert
	if status != http.StatusAccepted || !strings.Contains(body, `"rotation":{`) || !strings.Contains(body, `"result":"waiting"`) {
		t.Errorf("rotate = %d %s", status, body)
	}
	contains(t, e.get("/api/v1/audit?action=project.key_rotation", http.StatusOK), `"project":"fw"`)
}

func TestOnlyAProjectWithTheRelayHasAKeyToRenew(t *testing.T) {
	t.Parallel()
	for _, project := range []string{"plain", "nothing"} {
		t.Run(project, func(t *testing.T) {
			t.Parallel()
			// Arrange: plain is of a kind without the relay.
			e := newEnv(t)
			e.addProject("plain", "code")

			// Act
			status, _ := e.api(http.MethodPost, "/api/v1/projects/"+project+"/deploy-key/rotate", "")

			// Assert
			if status != http.StatusNotFound {
				t.Errorf("status = %d", status)
			}
		})
	}
}

func TestTheProjectPageTellsTheOwnerToReplaceTheNewKey(t *testing.T) {
	t.Parallel()
	// Arrange
	e, api := relayEnv(t)
	e.formTo("/local/projects/fw?msg=key-rotation", "/local/projects/fw/deploy-key/rotate", url.Values{"confirm": {"fw"}})
	contains(t, e.get("/local/projects/fw", http.StatusOK), "Waiting for the relay")
	k, err := e.deployKey("fw")
	if err != nil {
		t.Fatal(err)
	}
	pub := publicKey(t)

	// Act
	e.relayReport(api, `{"type":"deploy_key","project":"fw","detail":"`+pub+`","command":`+strconv.FormatInt(k.Rotation.Command, 10)+`}`)

	// Assert
	contains(t, e.get("/local/projects/fw", http.StatusOK), htmlText(pub), "Replace it on the git host", "The relay deleted the old key")
}

func TestTheProjectPageGivesTheReasonOfAFailedRotation(t *testing.T) {
	t.Parallel()
	// Arrange
	e, api := relayEnv(t)
	k, err := e.portal.opt.Relay.RequestKeyRotation(t.Context(), e.mustProject("fw"))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	e.relayReport(api, `{"type":"key_rotation_failed","project":"fw","detail":"deployKeys is off","command":`+strconv.FormatInt(k.Rotation.Command, 10)+`}`)

	// Assert
	contains(t, e.get("/local/projects/fw", http.StatusOK), "Failed", "deployKeys is off")
}

func TestANewKeyNeedsTheProjectNameTyped(t *testing.T) {
	t.Parallel()
	// Arrange
	e, _ := relayEnv(t)

	// Act
	e.formTo("/local/projects/fw?msg=name-mismatch", "/local/projects/fw/deploy-key/rotate", url.Values{"confirm": {"wrong"}})

	// Assert
	if k, _ := e.deployKey("fw"); k.Rotation != nil {
		t.Errorf("rotation = %+v", k.Rotation)
	}
}

func TestANewKeyFormForAProjectWithoutTheRelayIsRefused(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("plain", "code")

	// Act
	_, loc := e.form("/local/projects/plain/deploy-key/rotate", url.Values{"confirm": {"plain"}})

	// Assert
	if loc != "/local/projects/plain?msg=refused" {
		t.Errorf("location = %s", loc)
	}
}
