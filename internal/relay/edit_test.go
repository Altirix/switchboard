package relay_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	relaycap "github.com/Altirix/switchboard/internal/cap/relay"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gittest"
)

// cacheTip gives the commit of a branch in the gateway's cache of the project app, or "".
func (w *world) cacheTip(branch string) string {
	w.t.Helper()
	id, err := git.RevParse(context.Background(), filepath.Join(w.state, "projects", "app", "cache.git"), "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return id
}

// hideProjects makes the gateway list no project for the relay, as for a kind that no longer uses the relay.
func (w *world) hideProjects() {
	api := *w.apiH.h.Load()
	w.apiH.set(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/projects" {
			_, _ = rw.Write([]byte("[]"))
			return
		}
		api.ServeHTTP(rw, r)
	}))
}

// keyOf gives the public key of the project app as the gateway has it.
func (w *world) keyOf() relaycap.DeployKey {
	w.t.Helper()
	k, err := w.deployKey("app")
	if err != nil {
		w.t.Fatal(err)
	}
	return k
}

func TestAProjectWithANewRepoSyncsFromTheNewRemote(t *testing.T) {
	t.Parallel()
	// Arrange: the cache holds the old remote's main. The new remote's main shares no history with it.
	w := newWorld(t)
	w.startRelay()
	w.waitFor("the old remote in the cache", func() bool { return w.cacheTip("main") == w.remoteTip("main") })
	remote := gittest.Remote(t, gittest.Files("NEW"))
	newMain := gittest.Run(t, remote, "rev-parse", "refs/heads/main")

	// Act
	repo := remote
	if _, _, err := w.srv.UpdateProject(t.Context(), "app", gateway.ProjectChange{Repo: &repo}); err != nil {
		t.Fatal(err)
	}

	// Assert: the cache refuses a push that is not a fast-forward, so the old main must be gone for the new one to come.
	w.waitFor("the new remote in the cache", func() bool { return w.cacheTip("main") == newMain })
}

func TestARotatedKeyReplacesTheOldKey(t *testing.T) {
	t.Parallel()
	// Arrange
	w := newWorld(t)
	w.cfg.DeployKeys = true
	w.startRelay()
	w.waitFor("the first key", func() bool { return w.keyOf().PublicKey != "" })
	old := w.keyOf().PublicKey

	// Act
	if err := w.requestKey(t.Context(), "app", false); err != nil {
		t.Fatal(err)
	}

	// Assert: the gateway shows the new key, and the relay keeps only the new key.
	w.waitFor("the new key", func() bool { return w.keyOf().PublicKey != old })
	k := w.keyOf()
	pub, err := os.ReadFile(filepath.Join(w.cfg.StateDir, "keys", w.idOf("app")+".pub"))
	if err != nil || strings.TrimSpace(string(pub)) != k.PublicKey || k.Rotation == nil || k.Rotation.Result != relaycap.RotationDone {
		t.Errorf("key file %q, %v; key = %+v, rotation %+v", pub, err, k, k.Rotation)
	}
}

func TestARelayThatMakesNoKeysRefusesARotation(t *testing.T) {
	t.Parallel()
	// Arrange
	w := newWorld(t)
	w.startRelay()

	// Act
	if err := w.requestKey(t.Context(), "app", false); err != nil {
		t.Fatal(err)
	}

	// Assert
	w.waitFor("the refusal", func() bool { r := w.keyOf().Rotation; return r != nil && r.Result == relaycap.RotationFailed })
	if r := w.keyOf().Rotation; !strings.Contains(r.Detail, "deployKeys") {
		t.Errorf("rotation = %+v", r)
	}
}

func TestARotationOfAProjectThatTheRelayDoesNotServeIsRefused(t *testing.T) {
	t.Parallel()
	// Arrange: the gateway lists no project for the relay.
	w := newWorld(t)
	w.cfg.DeployKeys = true
	w.startRelay()
	w.waitFor("the first key", func() bool { return w.keyOf().PublicKey != "" })
	old := w.keyOf().PublicKey
	w.hideProjects()

	// Act
	if err := w.requestKey(t.Context(), "app", false); err != nil {
		t.Fatal(err)
	}

	// Assert: the relay kept the key, and says why.
	w.waitFor("the refusal", func() bool { r := w.keyOf().Rotation; return r != nil && r.Result == relaycap.RotationFailed })
	if k := w.keyOf(); k.PublicKey != old || !strings.Contains(k.Rotation.Detail, "does not list") {
		t.Errorf("key = %+v, rotation %+v", k, k.Rotation)
	}
}

func TestARotationRequestedWhileTheRelayIsDownIsDoneWhenItStarts(t *testing.T) {
	t.Parallel()
	// Arrange
	w := newWorld(t)
	w.cfg.DeployKeys = true
	stop := w.startRelay()
	w.waitFor("the first key", func() bool { return w.keyOf().PublicKey != "" })
	old := w.keyOf().PublicKey
	stop()
	if err := w.requestKey(t.Context(), "app", false); err != nil {
		t.Fatal(err)
	}

	// Act
	w.startRelay()

	// Assert
	w.waitFor("the new key", func() bool { return w.keyOf().PublicKey != old })
}
