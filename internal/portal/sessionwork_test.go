package portal

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
)

// gitSession makes a git project fw with one commit on main, opens a session in it and binds it. It gives the
// session and the commit of main.
func (e *env) gitSession() (sid, mainCommit string) {
	e.t.Helper()
	if _, err := e.srv.AddProject(e.t.Context(), gateway.Project{Name: "fw", Kind: "flaky", Repo: "https://github.com/acme/fw.git"}); err != nil {
		e.t.Fatal(err)
	}
	_, cache := e.seedRepo("fw", map[string]string{"README": "hello\n"}, nil)
	mainCommit, err := (gitx.Git{}).RevParse(context.Background(), cache, "refs/heads/main")
	if err != nil {
		e.t.Fatal(err)
	}
	sid = e.mcp.Open("fw", "")
	e.mcp.OK("fw", sid, "whoami", `{}`)
	return sid, mainCommit
}

func TestSessionPageShowsTheCommitsAndTheWorkspace(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	sid, mainCommit := e.gitSession()
	e.mcp.OK("fw", sid, "write", `{"path":"a.txt","content":"x"}`)
	e.mcp.OK("fw", sid, "write", `{"path":"b.txt","content":"y"}`)

	// Act
	body := e.get("/local/sessions/"+sid, http.StatusOK)

	// Assert
	contains(t, body, ">Commits<", "first", ">"+mainCommit[:7]+"<", "clone of cache", ">Workspace<",
		"<dt>Changed files</dt><dd>2</dd>", "<dt>Kind</dt><dd>flaky</dd>", "https://github.com/acme/fw/compare/main...agent/")
}

func TestSessionPageOfAScratchSessionHasNoClone(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)

	// Act
	body := e.get("/local/sessions/"+sid, http.StatusOK)

	// Assert
	contains(t, body, "No clone to read.", "<dt>Changed files</dt><dd>-</dd>", "<dt>Base commit</dt><dd>-</dd>")
	if strings.Contains(body, "Compare ↗") {
		t.Error("a session with no git project has a compare link")
	}
}

func TestSessionArgumentsShowOnlyWhenAskedAndTheAskIsAudited(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "echo", `{"text":"needle-42"}`)

	// Act
	hidden := e.get("/local/sessions/"+sid, http.StatusOK)
	api := e.get("/api/v1/sessions/"+sid, http.StatusOK)
	shown := e.get("/local/sessions/"+sid+"?args=1", http.StatusOK)

	// Assert
	if strings.Contains(hidden, "needle-42") || strings.Contains(api, "needle-42") {
		t.Error("the arguments show before the owner asks")
	}
	contains(t, hidden, `aria-pressed="false">Show arguments`)
	contains(t, shown, "needle-42", `aria-pressed="true">Show arguments`)
	audit := e.srv.AuditTail(10, func(a gateway.AuditEntry) bool { return a.Action == "session.arguments" })
	if len(audit) != 1 || audit[0].Session != sid || audit[0].Actor != "owner" {
		t.Errorf("audit = %+v", audit)
	}
}

func TestSessionPageListsTheNoticesThatWait(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "whoami", `{}`)
	if !e.srv.NotifySession("app", sid, "iface-conn-j1 changed") {
		t.Fatal("the session is not live")
	}

	// Act
	waiting := e.get("/local/sessions/"+sid, http.StatusOK)
	e.mcp.OK("app", sid, "whoami", `{}`) // The call takes the notice.
	taken := e.get("/local/sessions/"+sid, http.StatusOK)

	// Assert
	contains(t, waiting, "iface-conn-j1 changed", `<span class="count tone-warn">1</span>`)
	contains(t, taken, "No notices wait.", `<span class="count tone-neutral">0</span>`)
}

func TestSessionPageOfANewBranchInAnEmptyCacheHasNoCommits(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("fw", "flaky")
	sid := e.mcp.Open("fw", "")
	e.mcp.OK("fw", sid, "write", `{"path":"a.txt","content":"x"}`)

	// Act
	body := e.get("/local/sessions/"+sid, http.StatusOK)

	// Assert
	contains(t, body, "No commits yet.", "<dt>Changed files</dt><dd>1</dd>", "<dt>Base commit</dt><dd>-</dd>")
}
