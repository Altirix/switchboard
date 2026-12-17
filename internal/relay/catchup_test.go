package relay_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// events reads the gateway's log as it is now.
func (w *world) events() []gateway.Event {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return w.srv.EventsSince(ctx, 0)
}

func count(events []gateway.Event, match func(gateway.Event) bool) int {
	n := 0
	for _, e := range events {
		if match(e) {
			n++
		}
	}
	return n
}

// A session can ask for a sync before the relay starts. The relay answers it, so the session does not wait for the
// sync to time out.
func TestARequestMadeBeforeTheRelayStartsIsAnswered(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	api, srv := w.newGateway(), w.srv
	w.apiH.set(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusServiceUnavailable) }))
	w.startRelay()
	// The relay reaches the gateway only once the session's request is in its log.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		for since := int64(0); ctx.Err() == nil; {
			for _, e := range srv.EventsSince(ctx, since) {
				if e.Type == gateway.EventSyncRequested {
					w.apiH.set(api)
					return
				}
				since = e.Seq
			}
		}
	}()

	w.mcp.Open("app", "?branch=agent/early")

	if strings.Contains(w.log.String(), "did not sync the cache in time") {
		t.Error("the session waited for a sync that the relay did not answer")
	}
}

// A relay that starts answers no request that an earlier relay answered.
func TestARelayDoesNotAnswerARequestAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	stop := w.startRelay()
	w.mcp.Open("app", "?branch=agent/one")
	stop()
	var request int64
	for _, e := range w.events() {
		if e.Type == gateway.EventSyncRequested {
			request = e.Seq
		}
	}

	w.startRelay()

	// The relay handles events in order, so a second answer to the first request comes before the answer to a new one.
	w.mcp.Open("app", "?branch=agent/two")
	answers := count(w.events(), func(e gateway.Event) bool { return e.Type == gateway.EventSynced && e.Answers == request })
	if answers != 1 {
		t.Errorf("the request has %d answers, want 1", answers)
	}
}

// withKeyedProject gives a world whose relay makes deploy keys, with the project "other". It runs a first relay until
// it has made the key of "other", then stops it. It gives the key file of "other" and the key in it.
func withKeyedProject(t *testing.T) (*world, string, []byte) {
	t.Helper()
	w := newWorld(t)
	w.cfg.DeployKeys = true
	if _, err := w.srv.AddProject(gateway.Project{Name: "other", Kind: "code", Repo: filepath.Join(t.TempDir(), "none.git")}); err != nil {
		t.Fatal(err)
	}
	stop := w.startRelay()
	w.waitFor("the key of other", func() bool { k, _ := w.srv.DeployKey("other"); return k.PublicKey != "" })
	stop()
	keyFile := filepath.Join(w.cfg.StateDir, "keys", "other")
	key, err := os.ReadFile(keyFile) //nolint:gosec // G304: the test's own state folder.
	if err != nil {
		t.Fatal(err)
	}
	return w, keyFile, key
}

// A project removed while the relay is down loses its key when the relay starts.
func TestARelayDeletesTheKeyOfAProjectRemovedWhileItWasDown(t *testing.T) {
	t.Parallel()
	w, keyFile, _ := withKeyedProject(t)
	if err := w.srv.RemoveProject("other"); err != nil {
		t.Fatal(err)
	}

	w.startRelay()

	w.waitFor("the deletion of the key", func() bool { _, err := os.Stat(keyFile); return os.IsNotExist(err) })
}

// A project removed and then added again while the relay is down keeps its key: the later addition undid the removal.
func TestARelayKeepsTheKeyOfAProjectAddedAgainWhileItWasDown(t *testing.T) {
	t.Parallel()
	w, keyFile, key := withKeyedProject(t)
	if err := w.srv.RemoveProject("other"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.srv.AddProject(gateway.Project{Name: "other", Kind: "code", Repo: filepath.Join(t.TempDir(), "none.git")}); err != nil {
		t.Fatal(err)
	}

	w.startRelay()

	// The relay reports the key of "other" again once it has acted on the log.
	w.waitFor("the key of other", func() bool { k, _ := w.srv.DeployKey("other"); return k.PublicKey != "" })
	if now, err := os.ReadFile(keyFile); err != nil || string(now) != string(key) { //nolint:gosec // G304: the test's own state folder.
		t.Errorf("the key of other changed: %v", err)
	}
}
