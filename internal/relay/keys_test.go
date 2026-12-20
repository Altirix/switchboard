package relay_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/sshkey"
	"github.com/Altirix/switchboard/internal/testcmd"
)

// readOnlyMessage is what the fake host of readOnlySSH says to a write.
const readOnlyMessage = "ERROR: The key you are authenticating with has been marked as read only."

// readOnlySSH is an ssh command for a fake host that serves the remote for reads and refuses writes, as GitHub does
// for a deploy key without write access. git runs it in a shell, so each argument is quoted.
func readOnlySSH(t *testing.T, remote string) string {
	t.Helper()
	argv := testcmd.Command(t, "read-only-host", remote)
	for i, a := range argv {
		argv[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(argv, " ")
}

// readOnlyHost is the fake host of readOnlySSH: read-only-host REMOTE, then the arguments of ssh from git. The last
// of these is the command on the host.
func readOnlyHost(args []string) int {
	remote, command := args[0], args[len(args)-1]
	if !strings.HasPrefix(command, "git-upload-pack") {
		_, _ = fmt.Fprintln(os.Stderr, readOnlyMessage)
		return 1
	}
	git, err := exec.LookPath("git")
	if err == nil {
		err = syscall.Exec(git, []string{"git", "upload-pack", remote}, os.Environ()) //nolint:gosec // G204: a test fake.
	}
	_, _ = fmt.Fprintln(os.Stderr, "read-only-host:", err)
	return 1
}

// silent is a host that answers nothing: it waits for SIGTERM and writes no byte.
func silent([]string) int {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	<-c
	return 0
}

// idOf gives the ID of a project, which names its deploy key.
func (w *world) idOf(name string) string {
	for _, p := range w.srv.Projects() {
		if p.Name == name {
			return p.ID
		}
	}
	w.t.Fatalf("no project %s", name)
	return ""
}

func (w *world) check(project string) relaycap.AccessCheck {
	w.t.Helper()
	if err := w.requestKey(w.t.Context(), project, true); err != nil {
		w.t.Fatal(err)
	}
	var k relaycap.DeployKey
	w.waitFor("the access check of "+project, func() bool {
		k, _ = w.deployKey(project)
		return k.Check != nil && k.Check.Result != relaycap.AccessWaiting
	})
	return *k.Check
}

func TestDeployKeys(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.cfg.DeployKeys = true
	w.cfg.SSHCommands = map[string]string{"ro": readOnlySSH(t, w.remote)}
	for name, repo := range map[string]string{"ro": "ssh://example.invalid/x.git", "gone": filepath.Join(t.TempDir(), "none.git")} {
		if _, err := w.srv.AddProject(t.Context(), gateway.Project{Name: name, Kind: "code", Repo: repo}); err != nil {
			t.Fatal(err)
		}
	}
	w.startRelay()
	var k relaycap.DeployKey
	w.waitFor("the key of app", func() bool { k, _ = w.deployKey("app"); return k.PublicKey != "" })
	keyFile := filepath.Join(w.cfg.StateDir, "keys", w.idOf("app"))
	fi, err := os.Stat(keyFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("private key = %v, %v", fi, err)
	}
	pub, _ := os.ReadFile(keyFile + ".pub") //nolint:gosec // G304: a file of the test's relay.
	if fp, _ := sshkey.Fingerprint(string(pub)); strings.TrimSpace(string(pub)) != k.PublicKey || fp != k.Fingerprint || !strings.HasSuffix(k.PublicKey, " switchboard-app") {
		t.Fatalf("key = %+v, file %q", k, pub)
	}
	if c := w.check("app"); c.Result != relaycap.AccessOK || c.Done.IsZero() {
		t.Errorf("app = %+v", c)
	}
	// The owner sees the remote's own message, not git's command line.
	if c := w.check("ro"); c.Result != relaycap.AccessReadOnly || !strings.HasPrefix(c.Detail, readOnlyMessage) {
		t.Errorf("ro = %+v", c)
	}
	if c := w.check("gone"); c.Result != relaycap.AccessRefused || c.Detail == "" {
		t.Errorf("gone = %+v", c)
	}
	// The dry run pushed nothing.
	if tip := w.remoteTip("switchboard-access-check"); tip != "" {
		t.Errorf("the check pushed %s", tip)
	}
	gone := w.idOf("gone")
	if _, err := os.Stat(filepath.Join(w.cfg.StateDir, "keys", gone)); err != nil {
		t.Fatalf("the key is named by the project's ID: %v", err)
	}
	if err := w.srv.RemoveProject(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	// The next look at the projects deletes the key, before a check of another project.
	w.check("app")
	if _, err := os.Stat(filepath.Join(w.cfg.StateDir, "keys", gone)); !os.IsNotExist(err) {
		t.Errorf("the removed project's key is still there: %v", err)
	}
	w.waitFor("the note to remove the key from the repository", func() bool {
		return strings.Contains(w.log.String(), "remove it from the repository too")
	})
	if _, err := w.deployKey("gone"); err == nil {
		t.Error("a removed project has no key")
	}
	// A restart of the gateway: the relay reports each key again, and the gateway keeps it.
	w.startGateway()
	w.waitFor("the key after a restart", func() bool { k2, _ := w.deployKey("app"); return k2.PublicKey == k.PublicKey })
}

func TestRemovingAProjectWithNoDeployKeySaysNothingOfKeys(t *testing.T) {
	t.Parallel()
	// Arrange: a relay that makes no keys, and a second project.
	w := newWorld(t)
	if _, err := w.srv.AddProject(t.Context(), gateway.Project{Name: "other", Kind: "code", Repo: filepath.Join(t.TempDir(), "none.git")}); err != nil {
		t.Fatal(err)
	}
	w.startRelay()
	// The relay reads events from its start on: wait until it has started.
	w.waitFor("the relay's first sync", func() bool { return strings.Contains(w.log.String(), "type=synced project=app") })

	// Act: remove the project. The relay handles events in order, so the answer to a later check comes after it.
	if err := w.srv.RemoveProject(t.Context(), "other"); err != nil {
		t.Fatal(err)
	}
	w.check("app")

	// Assert
	if log := w.log.String(); strings.Contains(log, "deploy key") {
		t.Errorf("the log speaks of a deploy key:\n%s", log)
	}
}

// deployKey gives a project's deploy key from the relay's book.
func (w *world) deployKey(name string) (relaycap.DeployKey, error) {
	p, err := w.srv.RelayProject(name)
	if err != nil {
		return relaycap.DeployKey{}, err
	}
	return w.svc.Relay.DeployKey(context.Background(), p)
}

// requestKey asks the relay for a key rotation, or for an access check with check.
func (w *world) requestKey(ctx context.Context, name string, check bool) error {
	p, err := w.srv.RelayProject(name)
	if err != nil {
		return err
	}
	if check {
		_, err = w.svc.Relay.RequestAccessCheck(ctx, p)
	} else {
		_, err = w.svc.Relay.RequestKeyRotation(ctx, p)
	}
	return err
}
