package records

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/mcptest"
)

// The secret Mcp-Session-Id opens a session, so it reaches no commit, file, event, audit row or log line. The
// handle names the session there instead (docs/gateway.md, section 12.1).
func TestTheSecretSessionIDIsWrittenNowhere(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	raw := &mcptest.Client{T: t, Base: e.mcp.Base, HTTP: http.DefaultClient}
	secret := raw.Open("app", "")
	handle, _, _ := strings.Cut(secret, ".")
	raw.OK("app", secret, "echo", `{"address":"0x1050","name":"main","why":"strings"}`)
	raw.OK("app", secret, "write", `{"path":"a.txt","content":"one"}`)
	raw.OK("app", secret, "workspace_save", `{"message":"add a"}`)
	raw.OK("app", secret, "write", `{"path":"b.txt","content":"two"}`)
	raw.End("app", secret)

	commits := gittest.Run(t, filepath.Join(e.cfg.StateDir, "projects", "app", "cache.git"), "log", "--all", "--format=%B")
	events, err := json.Marshal(e.srv.EventsSince(canceled(), 0))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(commits, "WIP: session "+handle) || !strings.Contains(string(events), handle) {
		t.Fatalf("the commits and events must name the handle %s:\n%s\n%s", handle, commits, events)
	}
	for what, text := range map[string]string{"a commit": commits, "an event": string(events), "the log": e.log.String()} {
		if strings.Contains(text, secret) {
			t.Errorf("%s holds the secret session id", what)
		}
	}
	files := 0
	err = filepath.WalkDir(e.cfg.StateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		files++
		b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test's own temporary folder.
		if strings.Contains(path, secret) || strings.Contains(string(b), secret) {
			t.Errorf("%s holds the secret session id", path)
		}
		return err
	})
	if err != nil || files == 0 {
		t.Fatalf("walk of %d files: %v", files, err)
	}
}

// canceled is a context that has ended, so that EventsSince gives the events that the log holds without a wait.
func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
