package relay

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

func keyFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// A key of an older version is named by the project's name. It gets the project's ID, and a key of no listed project
// goes.
func TestReconcileKeysRenamesOldKeysAndDeletesKeysOfGoneProjects(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	dir := filepath.Join(state, "keys")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"app", "app.pub", "old", "old.pub"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := &Relay{cfg: Config{StateDir: state, DeployKeys: true}, log: slog.New(slog.DiscardHandler)}

	r.reconcileKeys(map[string]relayapi.Project{"app": {ID: "id1", Name: "app"}})

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	b, _ := root.ReadFile("id1")
	if got := keyFiles(t, dir); !slices.Equal(got, []string{"id1", "id1.pub"}) || string(b) != "app" {
		t.Errorf("keys = %v, id1 holds %q", got, b)
	}
}

func TestReconcileKeysDeletesEveryKeyWhenTheRelayMakesNone(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	dir := filepath.Join(state, "keys")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "id1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Relay{cfg: Config{StateDir: state}, log: slog.New(slog.DiscardHandler)}

	r.reconcileKeys(map[string]relayapi.Project{"app": {ID: "id1", Name: "app"}})

	if got := keyFiles(t, dir); len(got) != 0 {
		t.Errorf("keys = %v", got)
	}
}

// A public key without its private key would be reported for ever, and no push could use it.
func TestEnsureKeyWritesNoPublicKeyWithoutThePrivateKey(t *testing.T) {
	t.Parallel()
	r := &Relay{cfg: Config{StateDir: t.TempDir(), DeployKeys: true}, log: slog.New(slog.DiscardHandler)}
	p := relayapi.Project{ID: "id1", Name: "app"}
	if err := os.MkdirAll(r.keyPath(p), 0o700); err != nil { // A folder in its place makes the write fail.
		t.Fatal(err)
	}

	_, err := r.ensureKey(p)

	if got := keyFiles(t, r.keyDir()); err == nil || !slices.Equal(got, []string{"id1"}) {
		t.Errorf("ensureKey = %v, files = %v", err, got)
	}
}
