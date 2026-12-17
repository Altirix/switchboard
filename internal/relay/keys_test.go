package relay_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/sshkey"
)

// readOnlySSH is an ssh command for a fake host that serves the remote for reads and refuses writes, as GitHub does
// for a deploy key without write access.
func readOnlySSH(t *testing.T, remote string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "ssh")
	body := "#!/bin/sh\nfor a; do last=$a; done\ncase \"$last\" in\n" +
		"git-upload-pack*) exec git upload-pack '" + remote + "' ;;\n" +
		"*) echo 'ERROR: The key you are authenticating with has been marked as read only.' >&2; exit 1 ;;\nesac\n"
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
	if c := w.check("ro"); c.Result != gateway.AccessReadOnly || !strings.Contains(c.Detail, "read only") {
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
	if _, err := w.srv.DeployKey("gone"); err == nil {
		t.Error("a removed project has no key")
	}
	// A restart of the gateway: the relay reports each key again, and the gateway keeps it.
	w.startGateway()
	w.waitFor("the key after a restart", func() bool { k2, _ := w.srv.DeployKey("app"); return k2.PublicKey == k.PublicKey })
}
