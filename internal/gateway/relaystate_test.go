package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// reportAll posts reports as the relay, in order, and fails the test when the API refuses one.
func reportAll(t *testing.T, ts *httptest.Server, bodies ...string) {
	t.Helper()
	for _, body := range bodies {
		if status, out := relayDo(t, ts, http.MethodPost, "/v1/reports", body, testSecret); status != http.StatusNoContent {
			t.Fatalf("report %s: %d %s", body, status, out)
		}
	}
}

func TestAProjectHasNoRelayStateBeforeTheFirstReport(t *testing.T) {
	t.Parallel()
	// Arrange
	e, _ := relayEnv(t)

	// Act
	_, ok := e.srv.RelayState("app")

	// Assert
	if ok {
		t.Error("a project has a relay state before any report")
	}
}

func TestASyncThatReachesTheRemoteIsTheFetchTime(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)

	// Act
	reportAll(t, ts, `{"type":"synced","project":"app","commit":"abc"}`)

	// Assert
	st, ok := e.srv.RelayState("app")
	if !ok || !st.Fetched.Equal(e.clock.Now()) || !st.OK() {
		t.Errorf("state = %+v, %v; want fetched at %s and OK", st, ok, e.clock.Now())
	}
}

func TestAFailedSyncKeepsTheLastFetchAndSaysWhy(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	reportAll(t, ts, `{"type":"synced","project":"app","commit":"abc"}`)
	fetched := e.clock.Now()
	e.clock.Add(time.Minute)

	// Act
	reportAll(t, ts, `{"type":"synced","project":"app","detail":"failed: no route to host"}`)

	// Assert
	st, _ := e.srv.RelayState("app")
	if !st.Fetched.Equal(fetched) || st.SyncError != "failed: no route to host" || st.OK() {
		t.Errorf("state = %+v", st)
	}
}

func TestRefusedPushesCountUntilABranchIsPushed(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	refused := `{"type":"push_refused","project":"app","branch":"agent/x","commit":"c","detail":"rejected"}`
	reportAll(t, ts, refused, refused)
	counted, _ := e.srv.RelayState("app")

	// Act
	reportAll(t, ts, `{"type":"branch_pushed","project":"app","branch":"agent/x","commit":"d"}`)

	// Assert
	after, _ := e.srv.RelayState("app")
	if counted.Refused != 2 || after.Refused != 0 || !after.OK() {
		t.Errorf("refused before = %d, after a push = %+v", counted.Refused, after)
	}
}

func TestAReportOfAnotherTypeLeavesTheStateAlone(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)

	// Act
	reportAll(t, ts, `{"type":"access_checked","project":"app","detail":"ok"}`)

	// Assert
	if st, ok := e.srv.RelayState("app"); ok {
		t.Errorf("an access check made a relay state: %+v", st)
	}
}

func TestARemovedProjectForgetsItsRelayState(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	reportAll(t, ts, `{"type":"synced","project":"app","commit":"abc"}`)

	// Act
	must(t, e.srv.RemoveProject(t.Context(), "app"))
	e.addProject(Project{Name: "app", Kind: "code"})

	// Assert
	if st, ok := e.srv.RelayState("app"); ok {
		t.Errorf("a new project with the old name has the old state: %+v", st)
	}
}

func TestAnAddedProjectHasItsAddTime(t *testing.T) {
	t.Parallel()
	// Arrange
	e := projectEnv(t)

	// Act
	got := e.addProject(Project{Name: "app", Kind: "code"})

	// Assert
	if !got.Added.Equal(e.clock.Now()) {
		t.Errorf("Added = %s, want %s", got.Added, e.clock.Now())
	}
	if after := mustNew(t, e.cfg, Options{}).project("app"); !after.Added.Equal(e.clock.Now()) {
		t.Errorf("after a restart Added = %s", after.Added)
	}
}
