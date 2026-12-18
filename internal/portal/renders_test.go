package portal

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seedRender makes the cache of a project "board" of the render kind: main with one SVG, and a branch "agent" that
// changes it. It gives the commits of main and agent.
func (e *env) seedRender() (base, head string) {
	e.t.Helper()
	e.addProject("board", "cad")
	seed, cache := e.seedRepo("board", map[string]string{"top.svg": `<svg xmlns="http://www.w3.org/2000/svg"/>`, "notes.txt": "x"}, nil)
	gitRun(e.t, seed, nil, "checkout", "--quiet", "-b", "agent")
	if err := os.WriteFile(filepath.Join(seed, "top.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect/></svg>`), 0o600); err != nil {
		e.t.Fatal(err)
	}
	gitRun(e.t, seed, nil, "commit", "--quiet", "-am", "move a part")
	gitRun(e.t, seed, nil, "push", "--quiet", cache, "agent")
	b, _ := e.portal.git.RevParse(e.t.Context(), cache, "refs/heads/main")
	h, _ := e.portal.git.RevParse(e.t.Context(), cache, "refs/heads/agent")
	return b, h
}

func TestRenderView(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	base, head := e.seedRender()
	contains(t, e.get("/local/views", http.StatusOK), `href="/local/views/cad"`, ">render<")
	// The newest branch is picked first, and nothing is rendered yet.
	page := e.get("/local/views/cad", http.StatusOK)
	contains(t, page, `<option value="agent" selected>`, `<option value="`+head+`" selected>`, "move a part", "Diff to the base branch", ">Render</button>")
	e.formTo("msg=render-started", "/local/views/cad/render", url.Values{"project": {"board"}, "branch": {"agent"}, "commit": {head}, "diff": {"1"}, "base": {base}})
	e.portal.renders.Wait()
	page = e.get("/local/views/cad?project=board&branch=agent&diff=1", http.StatusOK)
	contains(t, page, "ready, 1 images", `src="/local/views/cad/images/board/`+head+`/top.svg"`, `class="base" src="/local/views/cad/images/board/`+base+`/top.svg"`, "render-stack diff")
	if strings.Contains(page, ">Render</button>") {
		t.Error("a ready render has no Render button")
	}
	img := e.do(http.MethodGet, "/local/views/cad/images/board/"+head+"/top.svg", nil, nil)
	if img.StatusCode != http.StatusOK || img.Header.Get("Content-Type") != "image/svg+xml" || !strings.Contains(img.Header.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(img.Body, "<rect/>") {
		t.Errorf("image = %d %v %q", img.StatusCode, img.Header, img.Body)
	}
	for _, bad := range []string{"board/" + head + "/notes.txt", "board/" + head + "/none.svg", "none/" + head + "/top.svg", "board/" + head[:10] + "/top.svg"} {
		e.get("/local/views/cad/images/"+bad, http.StatusNotFound)
	}
	e.get("/local/views/browser/images/board/"+head+"/top.svg", http.StatusNotFound)
	// The base branch shows no overlay of itself.
	page = e.get("/local/views/cad?project=board&branch=main&diff=1", http.StatusOK)
	if strings.Contains(page, "Diff to the base branch") {
		t.Error("the base branch has no diff")
	}
}

func TestRenderAPI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, head := e.seedRender()
	status, body := e.api(http.MethodGet, "/api/v1/projects/board/renders/"+head, "")
	if status != http.StatusOK || !strings.Contains(body, `"state":"none"`) {
		t.Fatalf("get = %d %s", status, body)
	}
	if status, body := e.api(http.MethodPost, "/api/v1/projects/board/renders/"+head, ""); status != http.StatusAccepted {
		t.Fatalf("start = %d %s", status, body)
	}
	e.portal.renders.Wait()
	if _, body := e.api(http.MethodGet, "/api/v1/projects/board/renders/"+head, ""); !strings.Contains(body, `"images":["top.svg"]`) {
		t.Fatalf("ready = %s", body)
	}
	if !strings.Contains(e.get("/local/audit", http.StatusOK), "render.start") {
		t.Error("a start is in the audit")
	}
	e.apiTo(http.StatusNotFound, http.MethodGet, "/api/v1/projects/board/renders/"+strings.Repeat("0", 40), "")
	e.addProject("plain", "code")
	e.apiTo(http.StatusNotFound, http.MethodGet, "/api/v1/projects/plain/renders/"+head, "")
	e.apiTo(http.StatusNotFound, http.MethodPost, "/api/v1/projects/none/renders/"+head, "")
	e.formTo("msg=refused", "/local/views/cad/render", url.Values{"project": {"board"}, "commit": {"nope"}})
}

func TestRenderViewEmpty(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	contains(t, e.get("/local/views/cad", http.StatusOK), "No projects.")
	e.addProject("board", "cad")
	contains(t, e.get("/local/views/cad", http.StatusOK), "has no commits on")
}

func TestTheRenderFormReturnsToThePickedCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	base, head := e.seedRender()

	_, loc := e.form("/local/views/cad/render", url.Values{"project": {"board"}, "branch": {"agent"}, "commit": {head}, "diff": {"1"}, "base": {base}})

	back, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	q := back.Query()
	if back.Path != "/local/views/cad" || q.Get("project") != "board" || q.Get("branch") != "agent" || q.Get("commit") != head || q.Get("diff") != "1" {
		t.Errorf("Location = %s", loc)
	}
}

func TestTheRenderPageShowsThePickedProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seedRender()
	e.addProject("deck", "cad")

	page := e.get("/local/views/cad?project=deck", http.StatusOK)

	contains(t, page, `<input type="hidden" name="project" value="deck">`, "has no commits on")
}

func TestTheRenderOfAnUnknownProjectSaysSo(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	_, body := e.api(http.MethodGet, "/api/v1/projects/none/renders/"+strings.Repeat("0", 40), "")

	contains(t, body, "no such project")
}

func TestAHostWithOnlyVNCViewsHasNoRenders(t *testing.T) {
	t.Parallel()
	e := newBareEnv(t, `{"browser":{"server":{"command":["/x"]},"projects":true,"capabilities":["view"],
		"view":{"type":"vnc","url":"https://edge.example/vnc.html"}}}`)
	e.addProject("b", "browser")

	status, _ := e.form("/local/views/browser/render", url.Values{"project": {"b"}, "commit": {strings.Repeat("0", 40)}})
	body := e.get("/local/views", http.StatusOK)

	if status != http.StatusNotFound {
		t.Errorf("the render form = %d, want no such route", status)
	}
	contains(t, body, `href="/local/views/browser"`)
	if strings.Contains(body, ">render<") {
		t.Error("a vnc view is listed as a render")
	}
}

func TestTheRenderViewListsTheFilesChangedSinceTheBaseBranch(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.seedRender()

	// Act
	page := e.get("/local/views/cad?project=board&branch=agent", http.StatusOK)

	// Assert
	contains(t, page, "Changed since main", `<span class="count tone-neutral">1</span>`, ">top.svg<", ">Changed<")
	if strings.Contains(page, ">notes.txt<") || strings.Contains(page, "Open session") {
		t.Error("the page lists a file that did not change, or a session that does not write the branch")
	}
}

func TestTheRenderViewOpensTheSessionThatWritesTheBranch(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	e.addProject("board", "cad")
	e.seedRepo("board", map[string]string{"top.svg": `<svg xmlns="http://www.w3.org/2000/svg"/>`}, nil)
	sid := e.mcp.Open("board", "")
	e.mcp.OK("board", sid, "write", `{"path":"new.txt","content":"x"}`)
	e.mcp.OK("board", sid, "workspace_save", `{"message":"add a file"}`)
	branch, _ := e.mcp.Status("board", sid, "workspace")["branch"].(string)

	// Act
	page := e.get("/local/views/cad?project=board&branch="+url.QueryEscape(branch), http.StatusOK)

	// Assert
	contains(t, page, `href="/local/sessions/`+sid+`">Open session</a>`, ">new.txt<", ">Added<")
}

func TestTheChangedListShowsFiftyFilesAndSaysWhenThereAreMore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		files int
		more  bool
	}{
		{name: "exactly the limit", files: 50, more: false},
		{name: "one over the limit", files: 51, more: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := newEnv(t)
			e.addProject("board", "cad")
			seed, cache := e.seedRepo("board", map[string]string{"top.svg": `<svg xmlns="http://www.w3.org/2000/svg"/>`}, nil)
			gitRun(t, seed, nil, "checkout", "--quiet", "-b", "agent/many")
			for i := range tc.files {
				if err := os.WriteFile(filepath.Join(seed, fmt.Sprintf("f%02d.txt", i)), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			gitRun(t, seed, nil, "add", ".")
			gitRun(t, seed, nil, "commit", "--quiet", "-m", "many files")
			gitRun(t, seed, nil, "push", "--quiet", cache, "agent/many")

			// Act
			page := e.get("/local/views/cad?project=board&branch=agent/many", http.StatusOK)

			// Assert
			contains(t, page, ">f00.txt<", ">f49.txt<")
			if got := strings.Contains(page, "The first 50 files show."); got != tc.more {
				t.Errorf("the note that more files changed shows: %v, want %v", got, tc.more)
			}
			if strings.Contains(page, ">f50.txt<") {
				t.Error("the list has more than 50 files")
			}
		})
	}
}
