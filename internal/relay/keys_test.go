package relay_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/sshkey"
)

// readOnlyMessage is what the fake host of readOnlySSH says to a write.
const readOnlyMessage = "ERROR: The key you are authenticating with has been marked as read only."

// readOnlySSH is an ssh command for a fake host that serves the remote for reads and refuses writes, as GitHub does
// for a deploy key without write access.
func readOnlySSH(t *testing.T, remote string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "ssh")
	body := "#!/bin/sh\nfor a; do last=$a; done\ncase \"$last\" in\n" +
		"git-upload-pack*) exec git upload-pack '" + remote + "' ;;\n" +
		"*) echo '" + readOnlyMessage + "' >&2; exit 1 ;;\nesac\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // G306: the test runs the script.
		t.Fatal(err)
	}
	return script
}

func (w *world) check(project string) gateway.AccessCheck {
	w.t.Helper()
	if _, err := w.srv.RequestAccessCheck(project); err != nil {
		w.t.Fatal(err)
	}
	var k gateway.DeployKey
	w.waitFor("the access check of "+project, func() bool {
		k, _ = w.srv.DeployKey(project)
		return k.Check != nil && k.Check.Result != gateway.AccessWaiting
	})
	return *k.Check
}

func TestDeployKeys(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.cfg.DeployKeys = true
	w.cfg.SSHCommands = map[string]string{"ro": readOnlySSH(t, w.remote)}
	for name, repo := range map[string]string{"ro": "ssh://example.invalid/x.git", "gone": filepath.Join(t.TempDir(), "none.git")} {
		if _, err := w.srv.AddProject(gateway.Project{Name: name, Kind: "code", Repo: repo}); err != nil {
			t.Fatal(err)
		}
	}
	w.startRelay()
	var k gateway.DeployKey
	w.waitFor("the key of app", func() bool { k, _ = w.srv.DeployKey("app"); return k.PublicKey != "" })
	keyFile := filepath.Join(w.cfg.StateDir, "keys", "app")
	fi, err := os.Stat(keyFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("private key = %v, %v", fi, err)
	}
	pub, _ := os.ReadFile(keyFile + ".pub") //nolint:gosec // G304: a file of the test's relay.
	if fp, _ := sshkey.Fingerprint(string(pub)); strings.TrimSpace(string(pub)) != k.PublicKey || fp != k.Fingerprint || !strings.HasSuffix(k.PublicKey, " switchboard-app") {
		t.Fatalf("key = %+v, file %q", k, pub)
	}
	if c := w.check("app"); c.Result != gateway.AccessOK || c.Done.IsZero() {
		t.Errorf("app = %+v", c)
	}
	// The owner sees the remote's own message, not git's command line.
	if c := w.check("ro"); c.Result != gateway.AccessReadOnly || !strings.HasPrefix(c.Detail, readOnlyMessage) {
		t.Errorf("ro = %+v", c)
	}
	if c := w.check("gone"); c.Result != gateway.AccessRefused || c.Detail == "" {
		t.Errorf("gone = %+v", c)
	}
	// The dry run pushed nothing.
	if tip := w.remoteTip("switchboard-access-check"); tip != "" {
		t.Errorf("the check pushed %s", tip)
	}
	if err := w.srv.RemoveProject("gone"); err != nil {
		t.Fatal(err)
	}
	w.waitFor("the removed project's key to go", func() bool {
		_, err := os.Stat(filepath.Join(w.cfg.StateDir, "keys", "gone"))
		return os.IsNotExist(err)
	})
	w.waitFor("the note to remove the key from the repository", func() bool {
		return strings.Contains(w.log.String(), "remove it from the repository too")
	})
	if _, err := w.srv.DeployKey("gone"); err == nil {
		t.Error("a removed project has no key")
	}
	// A restart of the gateway: the relay reports each key again, and the gateway keeps it.
	w.startGateway()
	w.waitFor("the key after a restart", func() bool { k2, _ := w.srv.DeployKey("app"); return k2.PublicKey == k.PublicKey })
}

func TestRemovingAProjectWithNoDeployKeySaysNothingOfKeys(t *testing.T) {
	t.Parallel()
	// Arrange: a relay that makes no keys, and a second project.
	w := newWorld(t)
	if _, err := w.srv.AddProject(gateway.Project{Name: "other", Kind: "code", Repo: filepath.Join(t.TempDir(), "none.git")}); err != nil {
		t.Fatal(err)
	}
	w.startRelay()
	// The relay reads events from its start on: wait until it has started.
	w.waitFor("the relay's first sync", func() bool { return strings.Contains(w.log.String(), "type=synced project=app") })

	// Act: remove the project. The relay handles events in order, so the answer to a later check comes after it.
	if err := w.srv.RemoveProject("other"); err != nil {
		t.Fatal(err)
	}
	w.check("app")

	// Assert
	if log := w.log.String(); strings.Contains(log, "deploy key") {
		t.Errorf("the log speaks of a deploy key:\n%s", log)
	}
}
