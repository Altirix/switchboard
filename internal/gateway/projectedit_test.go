package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

func ptr[T any](v T) *T { return &v }

// inApp is e with the MCP address of the project app.
func (e *env) inApp() *env {
	q := *e
	q.url = e.http.URL + "/app/mcp"
	return &q
}

// writeFileIn writes a file and makes its folders.
func writeFileIn(t *testing.T, path, body string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	writeFile(t, path, body)
}

// commandsOf gives the commands of a type that the outbox holds now.
func commandsOf(t *testing.T, e *env, typ string) []state.Command {
	t.Helper()
	var out []state.Command
	must(t, e.srv.State().View(t.Context(), func(tx *state.Tx) error {
		all, err := tx.Outbox(0)
		for _, c := range all {
			if c.Type == typ {
				out = append(out, c)
			}
		}
		return err
	}))
	return out
}

func TestAnEditedProjectKeepsItsChangeOverARestart(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/old.git"})

	// Act
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Repo: ptr("git@example.com:o/new.git"), BaseBranch: ptr("develop")})

	// Assert
	must(t, err)
	got := mustNew(t, e.cfg, Options{}).project("app")
	if got.Repo != "git@example.com:o/new.git" || got.BaseBranch != "develop" || got.Kind != "code" {
		t.Errorf("project after a restart = %+v", got.Project)
	}
}

func TestAnEditKeepsTheFieldsThatItDoesNotName(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/app.git", BaseBranch: "develop", Protected: []string{"release"}, MaxSessions: 2})

	// Act
	got, changed, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{MaxSessions: ptr(1)})

	// Assert
	want := Project{Name: "app", Kind: "code", Repo: "git@example.com:o/app.git", BaseBranch: "develop", Protected: []string{"release"}, MaxSessions: 1}
	if err != nil || !slices.Equal(changed, []string{FieldMaxSessions}) || got.Repo != want.Repo || got.BaseBranch != want.BaseBranch ||
		!slices.Equal(got.Protected, want.Protected) || got.MaxSessions != want.MaxSessions {
		t.Errorf("got %+v, changed %v, %v; want %+v", got, changed, err, want)
	}
}

func TestAnEditFillsInTheDefaultsAsAnAddDoes(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change ProjectChange
		check  func(Project) bool
	}{
		"an empty base branch is main":         {ProjectChange{BaseBranch: ptr("")}, func(p Project) bool { return p.BaseBranch == DefaultBaseBranch }},
		"no session limit is the kind's limit": {ProjectChange{MaxSessions: ptr(0)}, func(p Project) bool { return p.MaxSessions == DefaultMaxSessions }},
		"a limit above the kind's is lowered":  {ProjectChange{MaxSessions: ptr(99)}, func(p Project) bool { return p.MaxSessions == DefaultMaxSessions }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := projectEnv(t)
			e.addProject(Project{Name: "app", Kind: "code", BaseBranch: "develop", MaxSessions: 1})

			// Act
			got, _, err := e.srv.UpdateProject(t.Context(), "app", c.change)

			// Assert
			if err != nil || !c.check(got) {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

func TestAnEditThatBreaksARuleIsRefusedAndChangesNothing(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]ProjectChange{
		"bad base":          {BaseBranch: ptr("a..b")},
		"bad protected":     {Protected: &[]string{"-x"}},
		"control character": {Repo: ptr("a\nb")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := projectEnv(t)
			e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/app.git"})

			// Act
			_, _, err := e.srv.UpdateProject(t.Context(), "app", change)

			// Assert
			if got := e.srv.project("app"); err == nil || got.Repo != "git@example.com:o/app.git" || got.BaseBranch != "main" || got.Protected != nil {
				t.Errorf("err %v, project = %+v", err, got.Project)
			}
		})
	}
}

func TestOnlyAProjectOfAKindWithProjectsCanBeEdited(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"p", "nothing"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange: p is the project of a kind without projects.
			e := projectEnv(t)

			// Act
			_, _, err := e.srv.UpdateProject(t.Context(), name, ProjectChange{Repo: ptr("git@example.com:o/x.git")})

			// Assert
			if !errors.Is(err, ErrNoProjectToEdit) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestAnEditAsksTheRelayForASync(t *testing.T) {
	t.Parallel()
	// Arrange: adding the project asked for the first sync.
	e, _ := relayEnv(t)
	before := len(commandsOf(t, e, relayapi.CommandSync))

	// Act
	_, changed, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Repo: ptr("git@example.com:o/app2.git"), Protected: &[]string{"release"}})

	// Assert
	got := commandsOf(t, e, relayapi.CommandSync)
	if err != nil || len(got) != before+1 || got[len(got)-1].Project != "app" || !slices.Equal(changed, []string{"repo"}) {
		t.Errorf("commands = %+v, changed %v, %v", got, changed, err)
	}
}

func TestAnEditThatChangesNothingSavesNothingAndTellsNoOne(t *testing.T) {
	t.Parallel()
	// Arrange
	e, _ := relayEnv(t)
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Protected: &[]string{"release"}})
	must(t, err)
	before := len(commandsOf(t, e, relayapi.CommandSync))

	// Act: the same values, with the base branch named again in the protected list.
	_, changed, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{BaseBranch: ptr("main"), Protected: &[]string{"main", "release"}})

	// Assert
	if got := len(commandsOf(t, e, relayapi.CommandSync)); err != nil || changed != nil || got != before {
		t.Errorf("changed %v, %v, %d sync commands; want %d", changed, err, got, before)
	}
}

func TestANewRepoOrBaseBranchWaitsForTheLiveSessionsToEnd(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]ProjectChange{
		"repo":        {Repo: ptr("git@example.com:o/new.git")},
		"base branch": {BaseBranch: ptr("develop")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := projectEnv(t)
			e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/old.git"})
			e.inApp().open()

			// Act
			_, _, err := e.srv.UpdateProject(t.Context(), "app", change)

			// Assert
			if got := e.srv.project("app"); !errors.Is(err, ErrProjectBusy) || got.Repo != "git@example.com:o/old.git" || got.BaseBranch != "main" {
				t.Errorf("err %v, project = %+v", err, got.Project)
			}
		})
	}
}

func TestANewRepoWaitsForTheParkedSessionsToGo(t *testing.T) {
	t.Parallel()
	// Arrange: a session whose end step fails, so it parks with its work.
	e := newEnv(t, func(c *Config, o *Options) {
		editKind(c, func(k *Kind) { k.Capabilities = []string{"workspace"}; k.Workspace = "scratch"; k.Projects = true })
		c.Kinds["code"] = c.Kinds["p"]
		o.Capabilities = workspaceFactory(&fakeCap{endErr: errors.New("push refused")}, nil)
	})
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/old.git"})
	app := e.inApp()
	sid := app.open()
	app.tool(sid, "whoami")
	e.srv.session(sid).end("test")

	// Act
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Repo: ptr("git@example.com:o/new.git")})

	// Assert
	if !errors.Is(err, ErrProjectBusy) {
		t.Errorf("err = %v", err)
	}
}

func TestNewProtectedBranchesApplyWhileASessionIsLive(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	e.inApp().open()

	// Act
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Protected: &[]string{"agent/keep"}})

	// Assert: the gate's policy for the next push protects the new branch.
	status, body := relayDo(t, ts, http.MethodGet, "/v1/policy?project=app&branch=agent/keep", "", testSecret)
	if err != nil || status != http.StatusForbidden {
		t.Errorf("err %v; policy of a protected branch = %d %s", err, status, body)
	}
}

func TestALiveSessionStaysReachableAfterAnEditOfItsProject(t *testing.T) {
	t.Parallel()
	// Arrange: an edit puts a new project value in the table while the session is live.
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", MaxSessions: 2})
	app := e.inApp()
	sid := app.open()
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{MaxSessions: ptr(3)})
	must(t, err)

	// Act
	r := app.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":"c1","method":"tools/list","params":{}}`)

	// Assert
	if r.status != http.StatusOK {
		t.Errorf("a call after the edit = %d %s, want 200", r.status, r.body)
	}
}

func TestALowerSessionLimitAppliesToTheNextSession(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", MaxSessions: 2})
	e.inApp().open()
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{MaxSessions: ptr(1)})
	must(t, err)

	// Act
	r := e.inApp().do(http.MethodPost, "", initBody)

	// Assert
	if len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != CodeSessionLimit {
		t.Errorf("the second session = %d %s", r.status, r.body)
	}
}

func TestAProjectEditedDuringASessionStillCannotBeRemoved(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	e.inApp().open()
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Protected: &[]string{"release"}})
	must(t, err)

	// Act
	err = e.srv.RemoveProject(t.Context(), "app")

	// Assert
	if !errors.Is(err, ErrProjectBusy) {
		t.Errorf("remove = %v", err)
	}
}

func TestANewRepoMovesTheOldCacheAside(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/old.git"})
	writeFileIn(t, filepath.Join(ProjectDir(e.cfg.StateDir, "app"), "cache.git", "refs", "heads", "main"), "old\n")

	// Act
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Repo: ptr("git@example.com:o/new.git")})

	// Assert: no cache is in place, and the old one is kept beside it.
	must(t, err)
	if _, err := os.Stat(filepath.Join(ProjectDir(e.cfg.StateDir, "app"), "cache.git")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old cache is still in place: %v", err)
	}
	kept, _ := filepath.Glob(filepath.Join(ProjectDir(e.cfg.StateDir, "app"), RetiredCachePrefix+"*", "refs", "heads", "main"))
	if len(kept) != 1 {
		t.Errorf("kept = %v", kept)
	}
}

func TestANewBaseBranchKeepsTheCache(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/app.git"})
	head := filepath.Join(ProjectDir(e.cfg.StateDir, "app"), "cache.git", "refs", "heads", "main")
	writeFileIn(t, head, "old\n")

	// Act
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{BaseBranch: ptr("develop")})

	// Assert
	if _, statErr := os.Stat(head); err != nil || statErr != nil {
		t.Errorf("err %v; the cache moved: %v", err, statErr)
	}
}

func TestANewRepoIsRefusedWhenTheCacheCannotMove(t *testing.T) {
	t.Parallel()
	// Arrange: a file is in the place of the project's folder.
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code", Repo: "git@example.com:o/old.git"})
	writeFileIn(t, ProjectDir(e.cfg.StateDir, "app"), "")

	// Act
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Repo: ptr("git@example.com:o/new.git")})

	// Assert
	if got := e.srv.project("app"); err == nil || !strings.Contains(err.Error(), "cache") || got.Repo != "git@example.com:o/old.git" {
		t.Errorf("err %v, project = %+v", err, got.Project)
	}
}

func TestAnEditThatCannotBeSavedChangesNothing(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	brokenStore(t, e)

	// Act
	_, _, err := e.srv.UpdateProject(t.Context(), "app", ProjectChange{Protected: &[]string{"release"}})

	// Assert
	if got := e.srv.project("app"); err == nil || got.Protected != nil {
		t.Errorf("err %v, project = %+v", err, got.Project)
	}
}

func TestTheCacheTakesNoPushFromTheOldRemote(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		remote string
		want   int
	}{
		"the project's remote": {relayapi.RemoteID("git@example.com:o/app.git"), http.StatusOK},
		"another remote":       {relayapi.RemoteID("git@example.com:o/old.git"), http.StatusConflict},
		"no remote named":      {"", http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			_, ts := relayEnv(t)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/v1/git/app/cache.git/info/refs?service=git-receive-pack", nil)
			must(t, err)
			req.Header.Set("Authorization", "Bearer "+testSecret)
			if c.remote != "" {
				req.Header.Set(relayapi.HeaderRemote, c.remote)
			}

			// Act
			resp, err := ts.Client().Do(req)

			// Assert
			must(t, err)
			_ = resp.Body.Close()
			if resp.StatusCode != c.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, c.want)
			}
		})
	}
}

// waitDeployKey waits until the project app's key passes done.
func waitDeployKey(t *testing.T, e *env, done func(DeployKey) bool) DeployKey {
	t.Helper()
	var k DeployKey
	waitFor(t, "the deploy key", func() bool { k, _ = e.srv.DeployKey("app"); return done(k) })
	return k
}

func TestAKeyRotationWaitsForTheRelay(t *testing.T) {
	t.Parallel()
	// Arrange
	e, _ := relayEnv(t)
	reportKey(t, e, newKey(t))

	// Act
	k, err := e.srv.RequestKeyRotation(t.Context(), "app")

	// Assert
	got := commandsOf(t, e, relayapi.CommandRotateKey)
	if err != nil || k.Rotation == nil || k.Rotation.Result != RotationWaiting || len(got) != 1 || got[0].ID != k.Rotation.Command {
		t.Errorf("rotation = %+v, %v, commands %+v", k.Rotation, err, got)
	}
}

func TestANewKeyAnswersTheRotation(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	reportKey(t, e, newKey(t))
	k, err := e.srv.RequestKeyRotation(t.Context(), "app")
	must(t, err)
	pub := newKey(t)

	// Act
	status, _ := relayDo(t, ts, http.MethodPost, "/v1/reports", `{"type":"deploy_key","project":"app","detail":"`+pub+`","command":`+itoa(k.Rotation.Command)+`}`, testSecret)

	// Assert
	got := waitDeployKey(t, e, func(k DeployKey) bool { return k.PublicKey == pub })
	if status != http.StatusNoContent || got.Rotation == nil || got.Rotation.Result != RotationDone || got.Rotation.Done.IsZero() {
		t.Errorf("status %d, rotation = %+v", status, got.Rotation)
	}
}

func TestANewKeyWithNoRotationWaitingSaysNothingOfARotation(t *testing.T) {
	t.Parallel()
	// Arrange: a rotation that was answered, then a later new key.
	e, _ := relayEnv(t)
	reportKey(t, e, newKey(t))
	_, err := e.srv.RequestKeyRotation(t.Context(), "app")
	must(t, err)
	reportKey(t, e, newKey(t))
	pub := newKey(t)

	// Act
	reportKey(t, e, pub)

	// Assert
	if k, _ := e.srv.DeployKey("app"); k.PublicKey != pub || k.Rotation != nil {
		t.Errorf("key = %+v", k)
	}
}

func TestTheRelaysRefusalOfTheRotationGivesItsReason(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	pub := newKey(t)
	reportKey(t, e, pub)
	k, err := e.srv.RequestKeyRotation(t.Context(), "app")
	must(t, err)

	// Act
	status, _ := relayDo(t, ts, http.MethodPost, "/v1/reports", `{"type":"key_rotation_failed","project":"app","detail":"deployKeys is off","command":`+itoa(k.Rotation.Command)+`}`, testSecret)

	// Assert
	k, _ = e.srv.DeployKey("app")
	if status != http.StatusNoContent || k.PublicKey != pub || k.Rotation.Result != RotationFailed || k.Rotation.Detail != "deployKeys is off" {
		t.Errorf("status %d, key = %+v, rotation %+v", status, k, k.Rotation)
	}
}

func TestARefusalOfAnotherRotationChangesNothing(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	reportKey(t, e, newKey(t))
	k, err := e.srv.RequestKeyRotation(t.Context(), "app")
	must(t, err)

	// Act
	status, _ := relayDo(t, ts, http.MethodPost, "/v1/reports", `{"type":"key_rotation_failed","project":"app","detail":"old","command":`+itoa(k.Rotation.Command-1)+`}`, testSecret)

	// Assert
	k, _ = e.srv.DeployKey("app")
	if status != http.StatusNoContent || k.Rotation.Result != RotationWaiting {
		t.Errorf("status %d, rotation %+v", status, k.Rotation)
	}
}

func TestOnlyAProjectWithTheRelayHasAKeyToRotate(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"p", "nothing"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange: p is a project whose kind does not use the relay.
			e, _ := relayEnv(t)

			// Act
			_, err := e.srv.RequestKeyRotation(t.Context(), name)

			// Assert
			if err == nil || len(commandsOf(t, e, relayapi.CommandRotateKey)) != 0 {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
