package gateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Altirix/switchboard/internal/sshkey"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// newKey gives a new public key line.
func newKey(t *testing.T) string {
	t.Helper()
	_, pub, err := sshkey.Generate("c")
	must(t, err)
	return pub
}

// reportKey sends the relay's report of the project app's deploy key.
func reportKey(t *testing.T, e *env, pub string) {
	t.Helper()
	must(t, e.srv.Report(t.Context(), relayapi.Report{Type: relayapi.ReportDeployKey, Project: "app", Detail: pub}))
}

// answer sends the relay's answer to the access check with the ID command, and gives the status.
func answer(t *testing.T, ts *httptest.Server, detail string, command int64) int {
	t.Helper()
	status, _ := relayDo(t, ts, http.MethodPost, "/v1/reports",
		`{"type":"access_checked","project":"app","detail":"`+detail+`","command":`+strconv.FormatInt(command, 10)+`}`, testSecret)
	return status
}

func TestTheRelaysKeyReportIsStoredWithItsFingerprint(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	pub := newKey(t)

	// Act: the relay sends the line with a new line at its end.
	status, out := relayDo(t, ts, http.MethodPost, "/v1/reports", `{"type":"deploy_key","project":"app","detail":"`+pub+`\n"}`, testSecret)

	// Assert
	k, err := e.srv.DeployKey("app")
	fp, _ := sshkey.Fingerprint(pub)
	if status != http.StatusNoContent || err != nil || k.PublicKey != pub || k.Fingerprint != fp || k.Made.IsZero() {
		t.Errorf("status %d %s, key = %+v, %v", status, out, k, err)
	}
}

func TestABadKeyOrAccessReportIsRefused(t *testing.T) {
	t.Parallel()
	_, ts := relayEnv(t)
	for name, body := range map[string]string{
		"not an ed25519 key": `{"type":"deploy_key","project":"app","detail":"ssh-rsa AAAA"}`,
		"an unknown result":  `{"type":"access_checked","project":"app","detail":"maybe","command":1}`,
	} {
		if status, out := relayDo(t, ts, http.MethodPost, "/v1/reports", body, testSecret); status != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, status, out)
		}
	}
}

// A relay with a bug could send the private key after the public one. Nothing but the public line may be kept, as
// the portal, the events and the log show what is kept.
func TestAKeyReportWithMoreThanOneLineIsRefused(t *testing.T) {
	t.Parallel()
	e, ts := relayEnv(t)
	// The second line stands for the lines of a private key: "openssh-key-v1" in base64.
	detail := newKey(t) + `\nb3BlbnNzaC1rZXktdjE=`

	status, out := relayDo(t, ts, http.MethodPost, "/v1/reports", `{"type":"deploy_key","project":"app","detail":"`+detail+`"}`, testSecret)

	k, err := e.srv.DeployKey("app")
	if status != http.StatusBadRequest || err != nil || k.PublicKey != "" {
		t.Errorf("status %d %s, key = %+v, %v; want 400 and no key", status, out, k, err)
	}
}

func TestAnAccessCheckWaitsForTheRelay(t *testing.T) {
	t.Parallel()
	// Arrange
	e, _ := relayEnv(t)
	reportKey(t, e, newKey(t))

	// Act
	k, err := e.srv.RequestAccessCheck(t.Context(), "app")

	// Assert
	if err != nil || k.Check == nil || k.Check.Result != AccessWaiting || !k.Check.Done.IsZero() {
		t.Errorf("check = %+v, %v", k.Check, err)
	}
}

func TestTheAnswerToTheCheckGivesItsResult(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	reportKey(t, e, newKey(t))
	k, err := e.srv.RequestAccessCheck(t.Context(), "app")
	must(t, err)

	// Act
	status := answer(t, ts, "read_only: no write", k.Check.Command)

	// Assert
	k, _ = e.srv.DeployKey("app")
	if status != http.StatusNoContent || k.Check.Result != AccessReadOnly || k.Check.Detail != "no write" || k.Check.Done.IsZero() {
		t.Errorf("status %d, check = %+v", status, k.Check)
	}
}

func TestAnAnswerToAnotherCheckChangesNothing(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	reportKey(t, e, newKey(t))
	k, err := e.srv.RequestAccessCheck(t.Context(), "app")
	must(t, err)

	// Act: an answer to an older check comes late.
	status := answer(t, ts, "ok", k.Check.Command-1)

	// Assert: it is not an error, and the check still waits for its own answer.
	k, _ = e.srv.DeployKey("app")
	if status != http.StatusNoContent || k.Check.Result != AccessWaiting {
		t.Errorf("status %d, check = %+v", status, k.Check)
	}
}

func TestANewKeyClearsTheCheck(t *testing.T) {
	t.Parallel()
	// Arrange
	e, ts := relayEnv(t)
	reportKey(t, e, newKey(t))
	k, err := e.srv.RequestAccessCheck(t.Context(), "app")
	must(t, err)
	answer(t, ts, "ok", k.Check.Command)
	pub := newKey(t)

	// Act
	reportKey(t, e, pub)

	// Assert: the result was for the old key.
	if k, _ = e.srv.DeployKey("app"); k.Check != nil || k.PublicKey != pub {
		t.Errorf("key = %+v", k)
	}
}
