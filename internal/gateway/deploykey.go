package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/Altirix/switchboard/internal/sshkey"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// This file keeps each project's deploy key as the relay reports it, and the state of its access check
// (docs/design.md, section 14b). The relay makes the key and keeps the private half. The gateway sees only the
// public key.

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

// ErrNoRelay says that the project's kind does not use the relay, so it has no deploy key.
var ErrNoRelay = errors.New("the project's kind does not use the relay")

// deployKeys holds the deploy key of each project whose kind uses the relay, by project name.
var deployKeys state.Coll[DeployKey] = state.ProjectScope + "deploy-keys"

// relayProject gives the project of a kind that uses the relay.
func (s *Server) relayProject(name string) (Project, error) {
	p := s.project(name)
	if p == nil {
		return Project{}, fmt.Errorf("project %s: not found", name)
	}
	if !p.kind.Has("relay") {
		return Project{}, fmt.Errorf("project %s: %w", name, ErrNoRelay)
	}
	return p.Project, nil
}

// DeployKey gives a project's deploy key. A project whose key the relay has not reported has an empty one.
func (s *Server) DeployKey(name string) (DeployKey, error) {
	p, err := s.relayProject(name)
	if err != nil {
		return DeployKey{}, err
	}
	k, _, err := deployKeys.Read(s.base, s.opt.State, p.Name)
	return k, err
}

// errKeyLines refuses a deploy key report with more than the one line of a public key.
var errKeyLines = errors.New("a public key is one line of printable text")

// setDeployKey stores the public key that the relay reports. A new key clears the last check. A new key is the
// answer to a waiting rotation.
func (s *Server) setDeployKey(tx *state.Tx, project, line string) error {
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
	now := s.opt.Now().UTC()
	rot := k.Rotation
	if rot != nil && rot.Result == RotationWaiting {
		rot.Result, rot.Done = RotationDone, now
	} else {
		rot = nil
	}
	return deployKeys.Put(tx, project, DeployKey{PublicKey: line, Fingerprint: fp, Made: now, Rotation: rot})
}

// RequestKeyRotation asks the relay to delete the project's deploy key and make a new one. The new key comes later.
// Until the owner puts it on the git host, the relay cannot reach the remote.
func (s *Server) RequestKeyRotation(ctx context.Context, name string) (DeployKey, error) {
	return s.askRelay(ctx, name, relayapi.CommandRotateKey, func(k *DeployKey) **AccessCheck { return &k.Rotation })
}

// RequestAccessCheck asks the relay to check the project's deploy key. The answer comes later.
func (s *Server) RequestAccessCheck(ctx context.Context, name string) (DeployKey, error) {
	return s.askRelay(ctx, name, relayapi.CommandAccessCheck, func(k *DeployKey) **AccessCheck { return &k.Check })
}

// askRelay puts a command for the relay in the outbox, and keeps it in the field of the deploy key that field gives,
// to wait for the answer. Both are one transaction.
func (s *Server) askRelay(ctx context.Context, name, command string, field func(*DeployKey) **AccessCheck) (DeployKey, error) {
	p, err := s.relayProject(name)
	if err != nil {
		return DeployKey{}, err
	}
	var k DeployKey
	err = s.opt.State.Update(ctx, func(tx *state.Tx) error {
		id, err := tx.Enqueue(state.Command{Type: command, Project: p.Name})
		if err != nil {
			return err
		}
		if k, _, err = deployKeys.Get(tx, p.Name); err != nil {
			return err
		}
		*field(&k) = &AccessCheck{Requested: s.opt.Now().UTC(), Result: AccessWaiting, Command: id}
		return deployKeys.Put(tx, p.Name, k)
	})
	return k, err
}

// answerRelay stores the relay's answer to the request of the deploy key's field that field gives. An answer to an
// older request changes nothing.
func (s *Server) answerRelay(tx *state.Tx, rep relayapi.Report, result string, field func(*DeployKey) *AccessCheck) error {
	k, _, err := deployKeys.Get(tx, rep.Project)
	r := field(&k)
	if err != nil || r == nil || r.Command != rep.Command || r.Result != AccessWaiting {
		return err
	}
	r.Result, r.Detail, r.Done = result, strings.TrimSpace(rep.Detail), s.opt.Now().UTC()
	return deployKeys.Put(tx, rep.Project, k)
}

// setAccessCheck stores the relay's answer to an access check: the result, then a colon and the reason.
func (s *Server) setAccessCheck(tx *state.Tx, rep relayapi.Report) error {
	result, reason, _ := strings.Cut(rep.Detail, ":")
	switch result {
	case AccessOK, AccessReadOnly, AccessRefused:
	default:
		return fmt.Errorf("access result %q: use ok, read_only or refused", result)
	}
	rep.Detail = reason
	return s.answerRelay(tx, rep, result, func(k *DeployKey) *AccessCheck { return k.Check })
}
