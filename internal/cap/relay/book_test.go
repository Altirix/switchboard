package relay_test

import (
	"context"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/relay"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/sshkey"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

var app = gateway.Project{Name: "app", Kind: "code"}

// newKey gives a new public key line.
func newKey(t *testing.T) string {
	t.Helper()
	_, pub, err := sshkey.Generate("c")
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// send gives the gateway a report of the relay on the project app, and gives its error.
func (e *env) send(rep relayapi.Report) error {
	rep.Project = "app"
	return e.srv.Report(context.Background(), rep)
}

func (e *env) key(t *testing.T) relay.DeployKey {
	t.Helper()
	k, err := e.book.DeployKey(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (e *env) relayState() (relay.ProjectState, bool) {
	return e.book.State(context.Background(), "app")
}

// commands gives the commands of a type in the outbox.
func (e *env) commands(t *testing.T, typ string) []state.Command {
	t.Helper()
	var out []state.Command
	err := e.srv.State().View(t.Context(), func(tx *state.Tx) error {
		all, err := tx.Outbox(0)
		for _, c := range all {
			if c.Type == typ {
				out = append(out, c)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTheRelayStateFollowsTheReports(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, ok := e.relayState(); ok {
		t.Error("a project has a relay state before any report")
	}
	if err := e.send(relayapi.Report{Type: relayapi.ReportAccessChecked, Detail: "ok"}); err != nil {
		t.Fatal(err)
	}
	if st, ok := e.relayState(); ok {
		t.Errorf("an access check made a relay state: %+v", st)
	}
	if err := e.send(relayapi.Report{Type: relayapi.ReportSynced, Commit: "abc"}); err != nil {
		t.Fatal(err)
	}
	st, ok := e.relayState()
	if !ok || st.Fetched.IsZero() || st.SyncError != "" || st.Refused != 0 {
		t.Errorf("after a sync = %+v, %v", st, ok)
	}
	fetched := st.Fetched
	if err := e.send(relayapi.Report{Type: relayapi.ReportSynced, Detail: "failed: no route to host"}); err != nil {
		t.Fatal(err)
	}
	if st, _ = e.relayState(); !st.Fetched.Equal(fetched) || st.SyncError != "failed: no route to host" {
		t.Errorf("after a failed sync = %+v", st)
	}
	refused := relayapi.Report{Type: relayapi.ReportRefused, Branch: "agent/x", Commit: "c", Detail: "rejected"}
	for range 2 {
		if err := e.send(refused); err != nil {
			t.Fatal(err)
		}
	}
	if st, _ = e.relayState(); st.Refused != 2 {
		t.Errorf("refused = %d, want 2", st.Refused)
	}
	if err := e.send(relayapi.Report{Type: relayapi.ReportPushed, Branch: "agent/x", Commit: "d"}); err != nil {
		t.Fatal(err)
	}
	if st, _ = e.relayState(); st.Refused != 0 {
		t.Errorf("after a push = %+v", st)
	}
}

func TestARemovedProjectForgetsItsRelayState(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if err := e.send(relayapi.Report{Type: relayapi.ReportSynced, Commit: "abc"}); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.RemoveProject(t.Context(), "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.AddProject(t.Context(), app); err != nil {
		t.Fatal(err)
	}
	if st, ok := e.relayState(); ok {
		t.Errorf("a new project with the old name has the old state: %+v", st)
	}
}

func TestTheRelaysKeyReportIsStoredWithItsFingerprint(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	pub := newKey(t)

	// The relay sends the line with a new line at its end.
	err := e.send(relayapi.Report{Type: relayapi.ReportDeployKey, Detail: pub + "\n"})

	k := e.key(t)
	fp, _ := sshkey.Fingerprint(pub)
	if err != nil || k.PublicKey != pub || k.Fingerprint != fp || k.Made.IsZero() {
		t.Errorf("key = %+v, %v", k, err)
	}
}

// A relay with a bug could send the private key after the public one. Nothing but the public line may be kept, as
// the portal, the events and the log show what is kept.
func TestABadKeyOrAccessReportIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for name, rep := range map[string]relayapi.Report{
		"not an ed25519 key": {Type: relayapi.ReportDeployKey, Detail: "ssh-rsa AAAA"},
		"more than one line": {Type: relayapi.ReportDeployKey, Detail: newKey(t) + "\nb3BlbnNzaC1rZXktdjE="},
		"an unknown result":  {Type: relayapi.ReportAccessChecked, Detail: "maybe", Command: 1},
		"an unknown type":    {Type: "nonsense"},
	} {
		if err := e.send(rep); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if k := e.key(t); k.PublicKey != "" {
		t.Errorf("key = %+v", k)
	}
}

func TestTheAccessCheckWaitsForItsOwnAnswer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if err := e.send(relayapi.Report{Type: relayapi.ReportDeployKey, Detail: newKey(t)}); err != nil {
		t.Fatal(err)
	}
	k, err := e.book.RequestAccessCheck(t.Context(), app)
	if err != nil || k.Check == nil || k.Check.Result != relay.AccessWaiting || !k.Check.Done.IsZero() {
		t.Fatalf("check = %+v, %v", k.Check, err)
	}
	id := k.Check.Command

	// An answer to an older check comes late: it changes nothing.
	if err := e.send(relayapi.Report{Type: relayapi.ReportAccessChecked, Detail: "ok", Command: id - 1}); err != nil {
		t.Fatal(err)
	}
	if k = e.key(t); k.Check.Result != relay.AccessWaiting {
		t.Errorf("after an old answer = %+v", k.Check)
	}
	if err := e.send(relayapi.Report{Type: relayapi.ReportAccessChecked, Detail: "read_only: no write", Command: id}); err != nil {
		t.Fatal(err)
	}
	if k = e.key(t); k.Check.Result != relay.AccessReadOnly || k.Check.Detail != "no write" || k.Check.Done.IsZero() {
		t.Errorf("after its answer = %+v", k.Check)
	}

	// A new key clears the check: the result was for the old key.
	pub := newKey(t)
	if err := e.send(relayapi.Report{Type: relayapi.ReportDeployKey, Detail: pub}); err != nil {
		t.Fatal(err)
	}
	if k = e.key(t); k.Check != nil || k.PublicKey != pub {
		t.Errorf("after a new key = %+v", k)
	}
}

func TestAKeyRotationWaitsForTheRelay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	old := newKey(t)
	if err := e.send(relayapi.Report{Type: relayapi.ReportDeployKey, Detail: old}); err != nil {
		t.Fatal(err)
	}
	k, err := e.book.RequestKeyRotation(t.Context(), app)
	got := e.commands(t, relayapi.CommandRotateKey)
	if err != nil || k.Rotation == nil || k.Rotation.Result != relay.RotationWaiting || len(got) != 1 || got[0].ID != k.Rotation.Command {
		t.Fatalf("rotation = %+v, %v, commands %+v", k.Rotation, err, got)
	}
	id := k.Rotation.Command

	// A refusal of another rotation changes nothing.
	if err := e.send(relayapi.Report{Type: relayapi.ReportRotationFailed, Detail: "old", Command: id - 1}); err != nil {
		t.Fatal(err)
	}
	if k = e.key(t); k.Rotation.Result != relay.RotationWaiting {
		t.Errorf("after another refusal = %+v", k.Rotation)
	}
	if err := e.send(relayapi.Report{Type: relayapi.ReportRotationFailed, Detail: "deployKeys is off", Command: id}); err != nil {
		t.Fatal(err)
	}
	if k = e.key(t); k.PublicKey != old || k.Rotation.Result != relay.RotationFailed || k.Rotation.Detail != "deployKeys is off" {
		t.Errorf("after its refusal = %+v, %+v", k, k.Rotation)
	}
}

func TestANewKeyAnswersAWaitingRotationOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if err := e.send(relayapi.Report{Type: relayapi.ReportDeployKey, Detail: newKey(t)}); err != nil {
		t.Fatal(err)
	}
	k, err := e.book.RequestKeyRotation(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	pub := newKey(t)
	if err := e.send(relayapi.Report{Type: relayapi.ReportDeployKey, Detail: pub, Command: k.Rotation.Command}); err != nil {
		t.Fatal(err)
	}
	if k = e.key(t); k.PublicKey != pub || k.Rotation == nil || k.Rotation.Result != relay.RotationDone || k.Rotation.Done.IsZero() {
		t.Errorf("after the new key = %+v", k.Rotation)
	}

	// A later new key says nothing of a rotation.
	later := newKey(t)
	if err := e.send(relayapi.Report{Type: relayapi.ReportDeployKey, Detail: later}); err != nil {
		t.Fatal(err)
	}
	if k = e.key(t); k.PublicKey != later || k.Rotation != nil {
		t.Errorf("after a later key = %+v", k)
	}
}

func TestOnlyAProjectWithTheRelayTakesReports(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, name := range []string{"p", "nothing"} {
		err := e.srv.Report(t.Context(), relayapi.Report{Type: relayapi.ReportDeployKey, Project: name, Detail: newKey(t)})
		if err == nil {
			t.Errorf("%s: a report was taken", name)
		}
		if _, err := e.srv.RelayProject(name); err == nil {
			t.Errorf("%s: a relay project", name)
		}
	}
}
