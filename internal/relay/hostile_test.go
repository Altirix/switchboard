package relay_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/mcptest"
	"github.com/Altirix/switchboard/internal/relay"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// fakeRun runs a relay once against a fake gateway that lists projects, a JSON array. The relay syncs every project
// at its start, then asks for commands: the fake ends the run there. fakeRun gives the reports that the relay sent.
func fakeRun(t *testing.T, cfg relay.Config, projects string) []relayapi.Report {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var reports []relayapi.Report
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/projects":
			_, _ = io.WriteString(w, projects)
		case "/v1/commands":
			cancel()
			_, _ = io.WriteString(w, `{"commands":[]}`)
		case "/v1/reports":
			var rep relayapi.Report
			if err := json.NewDecoder(req.Body).Decode(&rep); err != nil {
				t.Error(err)
			}
			mu.Lock()
			reports = append(reports, rep)
			mu.Unlock()
		default:
			http.NotFound(w, req)
		}
	}))
	defer ts.Close()
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Gateway, cfg.SecretFile = ts.URL, secretFile
	r, err := relay.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return reports
}

// A project that the gateway could not have made is ignored: its name goes into paths and into the ssh command, and
// its branches into git's arguments.
func TestARelayIgnoresAProjectThatIsNotValid(t *testing.T) {
	t.Parallel()
	for name, project := range map[string]string{
		"a name that leaves the state folder": `{"name":"../escape","repo":"ssh://example.invalid/x.git","baseBranch":"main"}`,
		"a name with a quote":                 `{"name":"x'; touch pwned; '","repo":"ssh://example.invalid/x.git","baseBranch":"main"}`,
		"a base branch that is an option":     `{"name":"app","repo":"ssh://example.invalid/x.git","baseBranch":"--upload-pack=x"}`,
		"a protected branch with a colon":     `{"name":"app","repo":"ssh://example.invalid/x.git","baseBranch":"main","protected":["main:refs/heads/x"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			state := filepath.Join(dir, "state")

			reports := fakeRun(t, relay.Config{StateDir: state, DeployKeys: true}, "["+project+"]")

			if len(reports) != 0 {
				t.Errorf("the relay reported on the project: %+v", reports)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("the relay made %d entries", len(entries))
			}
		})
	}
}

// A project's repo on the relay's own host must not be in the relay's state folder, where another project's
// quarantine repository is. Its sync fails and gives no commit.
func TestARepoInTheRelaysStateFolderIsRefused(t *testing.T) {
	t.Parallel()
	for name, repo := range map[string]func(state string) string{
		"an absolute path": func(state string) string { return filepath.Join(state, "victim.git") },
		"a file address":   func(state string) string { return "file://" + filepath.Join(state, "victim.git") },
		"a relative path":  func(string) string { return "../victim.git" },
		"a path with an escape": func(state string) string {
			return "file://" + filepath.Join(state, "%76ictim.git")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			state := filepath.Join(t.TempDir(), "state")
			gittest.Run(t, "", "clone", "--quiet", "--bare", gittest.Remote(t, gittest.Files("secret")), filepath.Join(state, "victim.git"))
			projects, _ := json.Marshal([]relayapi.Project{{ID: "t1", Name: "thief", Repo: repo(state), BaseBranch: "main"}})

			reports := fakeRun(t, relay.Config{StateDir: state}, string(projects))

			if len(reports) != 1 || reports[0].Type != relayapi.ReportSynced || reports[0].Commit != "" || reports[0].Detail == "" {
				t.Errorf("reports = %+v", reports)
			}
		})
	}
}

// A repo on the relay's host outside its state folder still works, as an operator may keep a remote there.
func TestARepoOnTheRelaysHostOutsideItsStateFolderSyncs(t *testing.T) {
	t.Parallel()
	remote := gittest.Remote(t, gittest.Files("README"))
	projects, _ := json.Marshal([]relayapi.Project{{ID: "a1", Name: "app", Repo: remote, BaseBranch: "main"}})

	reports := fakeRun(t, relay.Config{StateDir: filepath.Join(t.TempDir(), "state")}, string(projects))

	if tip := gittest.Run(t, remote, "rev-parse", "main"); len(reports) != 1 || reports[0].Commit != tip {
		t.Errorf("reports = %+v, want a sync at %s", reports, tip)
	}
}

// commandRun runs a relay against a fake gateway with two commands of an unknown type: 1 for the project "first" and
// 2 for "second". answer gives the status of the nth report. The run ends when "second" has reported. It gives the log.
func commandRun(t *testing.T, answer func(n int, rep relayapi.Report) int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var n atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/commands":
			list := `{"id":1,"type":"x","project":"first"},{"id":2,"type":"x","project":"second"}`
			_, _ = io.WriteString(w, `{"commands":[`+list+`]}`)
		case "/v1/reports":
			var rep relayapi.Report
			if err := json.NewDecoder(req.Body).Decode(&rep); err != nil {
				t.Error(err)
			}
			w.WriteHeader(answer(int(n.Add(1)), rep))
			if rep.Project == "second" {
				cancel()
			}
		default:
			_, _ = io.WriteString(w, "[]")
		}
	}))
	defer ts.Close()
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	log := &mcptest.LogBuffer{}
	r, err := relay.New(relay.Config{Gateway: ts.URL, SecretFile: secretFile, StateDir: t.TempDir()}, slog.New(slog.NewTextHandler(log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.Retry = time.Millisecond
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("the relay never came to the second command")
	}
	return log.String()
}

// The kind of a project can lose the relay while a command waits. The gateway then answers 404 to every report on it.
func TestACommandOfAProjectWithoutTheRelayDoesNotStopTheNextOne(t *testing.T) {
	t.Parallel()
	commandRun(t, func(_ int, rep relayapi.Report) int {
		if rep.Project == "first" {
			return http.StatusNotFound
		}
		return http.StatusNoContent
	})
}

func TestTheRelayWaitsBeforeItRepeatsAReport(t *testing.T) {
	t.Parallel()

	log := commandRun(t, func(n int, _ relayapi.Report) int {
		if n == 1 {
			return http.StatusBadRequest
		}
		return http.StatusNoContent
	})

	if !strings.Contains(log, "the command stays in the outbox") {
		t.Errorf("log = %s", log)
	}
}
