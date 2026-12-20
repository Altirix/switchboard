package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/sshkey"
)

// relayReport sends a report as the relay does.
func (e *env) relayReport(api *httptest.Server, body string) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, api.URL+"/v1/reports", strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer a-secret-of-thirty-two-characters")
	resp, err := api.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		e.t.Fatalf("report %s = %d", body, resp.StatusCode)
	}
}

// htmlText is s as the page's template writes it in text: a key's "+" becomes "&#43;".
func htmlText(s string) string { return strings.ReplaceAll(s, "+", "&#43;") }

func TestDeployKeyPanel(t *testing.T) {
	t.Parallel()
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
	contains(t, e.get("/local/projects/fw", http.StatusOK), "Deploy key", "No key yet.")

	_, pub, err := sshkey.Generate("switchboard-fw")
	if err != nil {
		t.Fatal(err)
	}
	fp, _ := sshkey.Fingerprint(pub)
	e.relayReport(api, `{"type":"deploy_key","project":"fw","detail":"`+pub+`"}`)
	contains(t, e.get("/local/projects/fw", http.StatusOK), htmlText(pub), htmlText(fp), `href="https://github.com/owner/fw/settings/keys/new"`, "Not checked yet.", ">Check access</button>")

	e.formTo("/local/projects/fw?msg=access-check", "/local/projects/fw/access-check", nil)
	contains(t, e.get("/local/projects/fw", http.StatusOK), "Waiting for the relay")
	contains(t, e.get("/local/audit", http.StatusOK), "project.access_check")
	k, err := e.deployKey("fw")
	if err != nil || k.Check == nil {
		t.Fatalf("key = %+v, %v", k, err)
	}
	e.relayReport(api, `{"type":"access_checked","project":"fw","detail":"read_only: marked as read only","command":`+strconv.FormatInt(k.Check.Command, 10)+`}`)
	contains(t, e.get("/local/projects/fw", http.StatusOK), "Read only", "marked as read only")

	status, body := e.api(http.MethodGet, "/api/v1/projects/fw/deploy-key", "")
	if status != http.StatusOK || !strings.Contains(body, `"fingerprint":"`+fp+`"`) || !strings.Contains(body, `"result":"read_only"`) {
		t.Errorf("deploy key = %d %s", status, body)
	}
	if status, body := e.api(http.MethodPost, "/api/v1/projects/fw/access-check", ""); status != http.StatusAccepted || !strings.Contains(body, `"result":"waiting"`) {
		t.Errorf("check = %d %s", status, body)
	}
	e.addProject("plain", "code")
	for _, path := range []string{"/api/v1/projects/plain/deploy-key", "/api/v1/projects/none/deploy-key"} {
		e.apiTo(http.StatusNotFound, http.MethodGet, path, "")
	}
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/plain/access-check", "")
	e.formTo("/local/projects/plain?msg=refused", "/local/projects/plain/access-check", nil)
	if strings.Contains(e.get("/local/projects/plain", http.StatusOK), "Deploy key") {
		t.Error("a project without the relay has no key panel")
	}
}

func TestGithubPath(t *testing.T) {
	t.Parallel()
	for repo, want := range map[string]string{
		"git@github.com:o/r.git":       "o/r",
		"https://github.com/o/r/":      "o/r",
		"ssh://git@github.com/o/r.git": "o/r",
		"git@github.com:o/r/x.git":     "",
		"git@gitlab.example:o/r.git":   "",
	} {
		if got := githubPath(repo); got != want {
			t.Errorf("%s = %q, want %q", repo, got, want)
		}
	}
}

// deployKey gives a project's deploy key from the relay's book.
func (e *env) deployKey(name string) (relaycap.DeployKey, error) {
	p, err := e.srv.RelayProject(name)
	if err != nil {
		return relaycap.DeployKey{}, err
	}
	return e.portal.opt.Relay.DeployKey(context.Background(), p)
}

// mustProject gives a stored project.
func (e *env) mustProject(name string) gateway.Project {
	e.t.Helper()
	p, err := e.srv.RelayProject(name)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}
