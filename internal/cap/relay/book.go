// Package relay is the relay capability (docs/design.md, section 8.4). It keeps what the relay reports: the state of
// each project's sync, the last push of each branch, and each project's deploy key with its access check (section
// 14b). The gateway's relay API carries the reports here. At the end of a session the capability waits until the
// relay reports on the branch that the session published last, and workspace_status shows that report.
package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/sshkey"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// Book keeps what the relay reports, in the gateway's store. Main makes one, for the gateway, the capability and the
// portal. It implements gateway.RelayBook.
type Book struct {
	st *state.Store
	// Now is the clock of the owner's requests. Tests change it.
	Now func() time.Time
}

// NewBook makes the book of a gateway's store.
func NewBook(st *state.Store) *Book { return &Book{st: st, Now: time.Now} }

// Apply keeps what a report of the relay changes, in the transaction that removes its command from the outbox.
func (b *Book) Apply(tx *state.Tx, rep relayapi.Report, now time.Time) error {
	switch rep.Type {
	case relayapi.ReportSynced, relayapi.ReportPushed, relayapi.ReportRefused:
		return noteReport(tx, rep, now)
	case relayapi.ReportDeployKey:
		return setDeployKey(tx, rep.Project, rep.Detail, now)
	case relayapi.ReportAccessChecked:
		return setAccessCheck(tx, rep, now)
	case relayapi.ReportRotationFailed:
		return answerRelay(tx, rep, RotationFailed, now, func(k *DeployKey) *AccessCheck { return k.Rotation })
	}
	return errors.New("unknown type")
}

// State gives what the relay last reported of a project, or false before its first report or when the store cannot
// be read.
func (b *Book) State(ctx context.Context, project string) (ProjectState, bool) {
	st, ok, err := relayStates.Read(ctx, b.st, project)
	return st, ok && err == nil
}

// LastPush gives the relay's last report on a branch of a project, or false when there is none.
func (b *Book) LastPush(ctx context.Context, project, branch string) (Push, bool, error) {
	return pushes.Read(ctx, b.st, state.Key(project, branch))
}

// WaitPush waits until done accepts the relay's last report on a branch of a project, or ctx ends.
func (b *Book) WaitPush(ctx context.Context, project, branch string, done func(Push) bool) (Push, error) {
	for {
		changed := b.st.Changed()
		p, found, err := b.LastPush(ctx, project, branch)
		if err != nil || found && done(p) {
			return p, err
		}
		select {
		case <-ctx.Done():
			return p, ctx.Err()
		case <-changed:
		}
	}
}

// DeployKey gives a project's deploy key. A project whose key the relay has not reported has an empty one.
func (b *Book) DeployKey(ctx context.Context, p gateway.Project) (DeployKey, error) {
	k, _, err := deployKeys.Read(ctx, b.st, p.Name)
	return k, err
}

// ProjectState is what the relay last reported of a project.
type ProjectState struct {
	// Fetched is the time of the last sync that reached the remote, or zero.
	Fetched time.Time `json:"fetched,omitzero"`
	// SyncError is why the last sync failed. A sync that reaches the remote clears it.
	SyncError string `json:"syncError,omitempty"`
	// Refused counts the pushes that the remote or the gate refused since the last push of a branch.
	Refused int `json:"refused,omitempty"`
}

// OK reports whether the last sync reached the remote and no push failed since the last one that did.
func (r ProjectState) OK() bool { return r.SyncError == "" && r.Refused == 0 }

// Push is the relay's last report on a branch: it reached the remote, or the gate or the remote refused it.
type Push struct {
	// Pushed is true when Commit reached the remote, false when it was refused.
	Pushed bool   `json:"pushed"`
	Commit string `json:"commit,omitempty"`
	// Detail is why the push was refused.
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

var (
	// relayStates holds ProjectState by project name.
	relayStates state.Coll[ProjectState] = state.ProjectScope + "relay-states"
	// pushes holds Push by project name and branch.
	pushes state.Coll[Push] = state.ProjectScope + "pushes"
)

// noteReport keeps what a report of the relay says of its project and branch.
func noteReport(tx *state.Tx, rep relayapi.Report, now time.Time) error {
	st, _, err := relayStates.Get(tx, rep.Project)
	if err != nil {
		return err
	}
	switch rep.Type {
	case relayapi.ReportSynced:
		if rep.Commit == "" {
			st.SyncError = rep.Detail
		} else {
			st.Fetched, st.SyncError = now, ""
		}
	case relayapi.ReportPushed, relayapi.ReportRefused:
		pushed := rep.Type == relayapi.ReportPushed
		st.Refused++
		if pushed {
			st.Refused = 0
		}
		push := Push{Pushed: pushed, Commit: rep.Commit, Detail: rep.Detail, At: now}
		if err := pushes.Put(tx, state.Key(rep.Project, rep.Branch), push); err != nil {
			return err
		}
	default:
		return nil
	}
	return relayStates.Put(tx, rep.Project, st)
}

// The results of an access check.
const (
	AccessWaiting  = "waiting"
	AccessOK       = relayapi.AccessOK
	AccessReadOnly = relayapi.AccessReadOnly
	AccessRefused  = relayapi.AccessRefused
)

// DeployKey is a project's deploy key and its last access check.
type DeployKey struct {
	// PublicKey is the public key line, empty until the relay reports it.
	PublicKey   string       `json:"publicKey,omitempty"`
	Fingerprint string       `json:"fingerprint,omitempty"`
	Made        time.Time    `json:"made,omitzero"`
	Check       *AccessCheck `json:"check,omitempty"`
	// Rotation is the owner's last request for a new key, while it waits and after the new key came.
	Rotation *KeyRotation `json:"rotation,omitempty"`
}

// The states of a key rotation.
const (
	RotationWaiting = "waiting"
	// RotationDone means that the relay deleted the old key and reported a new one. The owner must replace the deploy
	// key on the git host.
	RotationDone   = "done"
	RotationFailed = "failed"
)

// AccessCheck is one request to the relay: a check of the deploy key's access to the remote, or a new key.
type AccessCheck struct {
	Requested time.Time `json:"requested"`
	Done      time.Time `json:"done,omitzero"`
	// Result is AccessWaiting (RotationWaiting) until the relay answers.
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
	// Command is the ID of the request in the outbox, so that only its answer counts.
	Command int64 `json:"command"`
}

// KeyRotation is one request for a new deploy key. It has the fields of an access check.
type KeyRotation = AccessCheck

// deployKeys holds the deploy key of each project whose kind uses the relay, by project name.
var deployKeys state.Coll[DeployKey] = state.ProjectScope + "deploy-keys"

// errKeyLines refuses a deploy key report with more than the one line of a public key.
var errKeyLines = errors.New("a public key is one line of printable text")

// setDeployKey stores the public key that the relay reports. A new key clears the last check. A new key is the
// answer to a waiting rotation.
func setDeployKey(tx *state.Tx, project, line string, now time.Time) error {
	line = strings.TrimSpace(line)
	if strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) }) {
		// A public key is one line. More lines could carry a private key into the portal, the events and the log.
		return errKeyLines
	}
	fp, err := sshkey.Fingerprint(line)
	if err != nil {
		return err
	}
	k, _, err := deployKeys.Get(tx, project)
	if err != nil || k.PublicKey == line {
		return err
	}
	rot := k.Rotation
	if rot != nil && rot.Result == RotationWaiting {
		rot.Result, rot.Done = RotationDone, now
	} else {
		rot = nil
	}
	return deployKeys.Put(tx, project, DeployKey{PublicKey: line, Fingerprint: fp, Made: now, Rotation: rot})
}

// RequestKeyRotation asks the relay to delete the project's deploy key and make a new one. The new key comes later.
// Until the owner puts it on the git host, the relay cannot reach the remote. The project's kind must use the relay.
func (b *Book) RequestKeyRotation(ctx context.Context, p gateway.Project) (DeployKey, error) {
	return b.ask(ctx, p, relayapi.CommandRotateKey, func(k *DeployKey) **AccessCheck { return &k.Rotation })
}

// RequestAccessCheck asks the relay to check the project's deploy key. The answer comes later.
func (b *Book) RequestAccessCheck(ctx context.Context, p gateway.Project) (DeployKey, error) {
	return b.ask(ctx, p, relayapi.CommandAccessCheck, func(k *DeployKey) **AccessCheck { return &k.Check })
}

// ask puts a command for the relay in the outbox, and keeps it in the field of the deploy key that field gives, to
// wait for the answer. Both are one transaction.
func (b *Book) ask(ctx context.Context, p gateway.Project, command string, field func(*DeployKey) **AccessCheck) (DeployKey, error) {
	var k DeployKey
	err := b.st.Update(ctx, func(tx *state.Tx) error {
		id, err := tx.Enqueue(state.Command{Type: command, Project: p.Name})
		if err != nil {
			return err
		}
		if k, _, err = deployKeys.Get(tx, p.Name); err != nil {
			return err
		}
		*field(&k) = &AccessCheck{Requested: b.Now().UTC(), Result: AccessWaiting, Command: id}
		return deployKeys.Put(tx, p.Name, k)
	})
	return k, err
}

// answerRelay stores the relay's answer to the request of the deploy key's field that field gives. An answer to an
// older request changes nothing.
func answerRelay(tx *state.Tx, rep relayapi.Report, result string, now time.Time, field func(*DeployKey) *AccessCheck) error {
	k, _, err := deployKeys.Get(tx, rep.Project)
	r := field(&k)
	if err != nil || r == nil || r.Command != rep.Command || r.Result != AccessWaiting {
		return err
	}
	r.Result, r.Detail, r.Done = result, strings.TrimSpace(rep.Detail), now
	return deployKeys.Put(tx, rep.Project, k)
}

// setAccessCheck stores the relay's answer to an access check: the result, then a colon and the reason.
func setAccessCheck(tx *state.Tx, rep relayapi.Report, now time.Time) error {
	result, reason, _ := strings.Cut(rep.Detail, ":")
	switch result {
	case AccessOK, AccessReadOnly, AccessRefused:
	default:
		return fmt.Errorf("access result %q: use ok, read_only or refused", result)
	}
	rep.Detail = reason
	return answerRelay(tx, rep, result, now, func(k *DeployKey) *AccessCheck { return k.Check })
}
