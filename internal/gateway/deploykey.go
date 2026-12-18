package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/Altirix/switchboard/internal/sshkey"
)

// This file keeps each project's deploy key as the relay reports it, and the state of its access check
// (docs/design.md, section 14b). The relay makes the key and keeps the private half. The gateway sees only the
// public key.

// The results of an access check.
const (
	AccessWaiting  = "waiting"
	AccessOK       = "ok"
	AccessReadOnly = "read_only"
	AccessRefused  = "refused"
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
	// Epoch and Seq name the request event, so that only its answer counts.
	Epoch string `json:"epoch"`
	Seq   int64  `json:"seq"`
}

// KeyRotation is one request for a new deploy key. It has the fields of an access check.
type KeyRotation = AccessCheck

// ErrNoRelay says that the project's kind does not use the relay, so it has no deploy key.
var ErrNoRelay = errors.New("the project's kind does not use the relay")

func (s *Server) deployKeyPath(project string) string {
	return filepath.Join(ProjectDir(s.cfg.StateDir, project), "deploy-key.json")
}

// relayProject gives the stored name of a project whose kind uses the relay.
func (s *Server) relayProject(name string) (string, error) {
	p := s.project(name)
	if p == nil {
		return "", fmt.Errorf("project %s: not found", name)
	}
	if !p.kind.Has("relay") {
		return "", fmt.Errorf("project %s: %w", name, ErrNoRelay)
	}
	return p.Name, nil
}

// DeployKey gives a project's deploy key. A project whose key the relay has not reported has an empty one.
func (s *Server) DeployKey(name string) (DeployKey, error) {
	project, err := s.relayProject(name)
	if err != nil {
		return DeployKey{}, err
	}
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	return s.readDeployKey(project), nil
}

func (s *Server) readDeployKey(project string) DeployKey {
	var k DeployKey
	b, err := os.ReadFile(s.deployKeyPath(project))
	if err == nil {
		_ = json.Unmarshal(b, &k) // A broken file reads as no key, and the relay's next report writes it again.
	}
	return k
}

// updateDeployKey changes a project's deploy key under the lock and writes it.
func (s *Server) updateDeployKey(project string, change func(*DeployKey) bool) (DeployKey, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	k := s.readDeployKey(project)
	if !change(&k) {
		return k, nil
	}
	if err := os.MkdirAll(ProjectDir(s.cfg.StateDir, project), 0o750); err != nil {
		return k, err
	}
	return k, writeJSONFile(s.deployKeyPath(project), k)
}

func (s *Server) forgetDeployKey(project string) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	_ = os.Remove(s.deployKeyPath(project))
}

// errKeyLines refuses a deploy key report with more than the one line of a public key.
var errKeyLines = errors.New("a public key is one line of printable text")

// setDeployKey stores the public key that the relay reports. A new key clears the last check.
func (s *Server) setDeployKey(project, line string) error {
	line = strings.TrimSpace(line)
	if strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) }) {
		// A public key is one line. More lines could carry a private key into the portal, the events and the log.
		return errKeyLines
	}
	fp, err := sshkey.Fingerprint(line)
	if err != nil {
		return err
	}
	_, err = s.updateDeployKey(project, func(k *DeployKey) bool {
		if k.PublicKey == line {
			return false
		}
		now := s.opt.Now().UTC()
		// The first new key after a request is its answer, also when a relay restart lost the request's number.
		rot := k.Rotation
		if rot != nil && rot.Result == RotationWaiting {
			rot.Result, rot.Done = RotationDone, now
		} else {
			rot = nil
		}
		*k = DeployKey{PublicKey: line, Fingerprint: fp, Made: now, Rotation: rot}
		return true
	})
	return err
}

// RequestKeyRotation asks the relay to delete the project's deploy key and make a new one. The new key comes later.
// Until the owner puts it on the git host, the relay cannot reach the remote.
func (s *Server) RequestKeyRotation(name string) (DeployKey, error) {
	return s.askRelay(name, EventKeyRotationRequested, func(k *DeployKey) **AccessCheck { return &k.Rotation })
}

// RequestAccessCheck asks the relay to check the project's deploy key. The answer comes later.
func (s *Server) RequestAccessCheck(name string) (DeployKey, error) {
	return s.askRelay(name, EventAccessCheckRequested, func(k *DeployKey) **AccessCheck { return &k.Check })
}

// askRelay emits a request to the relay of a project whose kind uses it, and keeps it in the field of the deploy key
// that field gives, to wait for the answer.
func (s *Server) askRelay(name, event string, field func(*DeployKey) **AccessCheck) (DeployKey, error) {
	project, err := s.relayProject(name)
	if err != nil {
		return DeployKey{}, err
	}
	e := s.Emit(Event{Type: event, Project: project})
	return s.updateDeployKey(project, func(k *DeployKey) bool {
		*field(k) = &AccessCheck{Requested: e.Time, Result: AccessWaiting, Epoch: s.epoch, Seq: e.Seq}
		return true
	})
}

// answers reports whether the relay's answer with the seq answers is for the request r of this gateway run.
func (s *Server) answers(r *AccessCheck, answers int64) bool {
	return r != nil && r.Seq == answers && r.Epoch == s.epoch
}

// setRotationFailed stores the relay's refusal of the rotation with the seq answers. A refusal of an older request,
// or of a request of an earlier gateway run, changes nothing.
func (s *Server) setRotationFailed(project string, answers int64, detail string) error {
	_, err := s.updateDeployKey(project, func(k *DeployKey) bool {
		r := k.Rotation
		if !s.answers(r, answers) || r.Result != RotationWaiting {
			return false
		}
		r.Result, r.Detail, r.Done = RotationFailed, strings.TrimSpace(detail), s.opt.Now().UTC()
		return true
	})
	return err
}

// setAccessCheck stores the relay's answer to the check with the seq answers. An answer to an older check, or to a
// check of an earlier gateway run, changes nothing.
func (s *Server) setAccessCheck(project string, answers int64, detail string) error {
	result, reason, _ := strings.Cut(detail, ":")
	switch result {
	case AccessOK, AccessReadOnly, AccessRefused:
	default:
		return fmt.Errorf("access result %q: use ok, read_only or refused", result)
	}
	_, err := s.updateDeployKey(project, func(k *DeployKey) bool {
		if !s.answers(k.Check, answers) {
			return false
		}
		k.Check.Result, k.Check.Detail, k.Check.Done = result, strings.TrimSpace(reason), s.opt.Now().UTC()
		return true
	})
	return err
}
