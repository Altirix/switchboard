package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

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
}

// AccessCheck is one check of the deploy key's access to the remote.
type AccessCheck struct {
	Requested time.Time `json:"requested"`
	Done      time.Time `json:"done,omitzero"`
	// Result is AccessWaiting until the relay answers.
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
	// Epoch and Seq name the request event, so that only its answer counts.
	Epoch string `json:"epoch"`
	Seq   int64  `json:"seq"`
}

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

// setDeployKey stores the public key that the relay reports. A new key clears the last check.
func (s *Server) setDeployKey(project, line string) error {
	line = strings.TrimSpace(line)
	fp, err := sshkey.Fingerprint(line)
	if err != nil {
		return err
	}
	_, err = s.updateDeployKey(project, func(k *DeployKey) bool {
		if k.PublicKey == line {
			return false
		}
		*k = DeployKey{PublicKey: line, Fingerprint: fp, Made: s.opt.Now().UTC()}
		return true
	})
	return err
}

// RequestAccessCheck asks the relay to check the project's deploy key. The answer comes later.
func (s *Server) RequestAccessCheck(name string) (DeployKey, error) {
	project, err := s.relayProject(name)
	if err != nil {
		return DeployKey{}, err
	}
	e := s.Emit(Event{Type: EventAccessCheckRequested, Project: project})
	return s.updateDeployKey(project, func(k *DeployKey) bool {
		k.Check = &AccessCheck{Requested: e.Time, Result: AccessWaiting, Epoch: s.epoch, Seq: e.Seq}
		return true
	})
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
		if k.Check == nil || k.Check.Seq != answers || k.Check.Epoch != s.epoch {
			return false
		}
		k.Check.Result, k.Check.Detail, k.Check.Done = result, strings.TrimSpace(reason), s.opt.Now().UTC()
		return true
	})
	return err
}
