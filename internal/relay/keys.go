package relay

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/sshkey"
)

// This file is the relay's deploy keys (docs/design.md, section 14b). With deployKeys on, the relay makes an
// ed25519 key for each project in <stateDir>/keys, mode 0600. It reports only the public key to the gateway. The
// private key never leaves the relay's state folder.

// accessRef is the branch that the access check's dry-run push names. Nothing is pushed.
const accessRef = "refs/heads/switchboard-access-check"

func (r *Relay) keyPath(project string) string {
	return filepath.Join(r.cfg.StateDir, "keys", project)
}

// sshCommand gives the ssh command of a project: its own from sshCommands, else the base command with the project's
// deploy key when the relay makes keys, else the base command.
func (r *Relay) sshCommand(project string) string {
	if s, ok := r.cfg.SSHCommands[project]; ok {
		return s
	}
	if !r.cfg.DeployKeys {
		return r.cfg.SSHCommand
	}
	// The state folder has no quote, so the path needs no other escape in the shell that runs core.sshCommand.
	return cmp.Or(r.cfg.SSHCommand, "ssh") + " -i '" + r.keyPath(project) + "' -o IdentitiesOnly=yes"
}

// ensureKey makes the project's key when it has none, and gives its public key line.
func (r *Relay) ensureKey(project string) (string, error) {
	path := r.keyPath(project)
	if b, err := os.ReadFile(path + ".pub"); err == nil { //nolint:gosec // G304: the path is in the relay's state folder.
		return strings.TrimSpace(string(b)), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	priv, pub, err := sshkey.Generate("switchboard-" + project)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	// The private key first: a public key without it would hide a missing private key.
	if err := gateway.WriteFileAtomic(path, priv); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}
	if err := gateway.WriteFileAtomic(path+".pub", []byte(pub+"\n")); err != nil {
		return "", err
	}
	r.log.Info("made a deploy key", "project", project)
	return pub, nil
}

// reportKeys makes the missing keys and reports each key that this gateway run has not seen.
func (r *Relay) reportKeys(ctx context.Context) {
	if !r.cfg.DeployKeys {
		return
	}
	for _, p := range r.projectList() {
		pub, err := r.ensureKey(p.Name)
		if err != nil {
			r.log.Warn("cannot make the deploy key", "project", p.Name, "error", err.Error())
			continue
		}
		r.mu.Lock()
		seen := r.reported[p.Name] == pub
		r.mu.Unlock()
		if seen {
			continue
		}
		if r.report(ctx, gateway.Report{Type: gateway.EventDeployKey, Project: p.Name, Detail: pub}) {
			r.mu.Lock()
			r.reported[p.Name] = pub
			r.mu.Unlock()
		}
	}
}

// removeKey deletes the key of a removed project. A key made while deployKeys was on goes too, when it is off now.
func (r *Relay) removeKey(project string) {
	if !validProject(project) {
		return
	}
	r.mu.Lock()
	delete(r.reported, project)
	r.mu.Unlock()
	removed := false
	for _, f := range []string{r.keyPath(project), r.keyPath(project) + ".pub"} {
		err := os.Remove(f)
		if err == nil {
			removed = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			r.log.Warn("cannot delete the deploy key", "project", project, "error", err.Error())
		}
	}
	if removed {
		r.log.Info("deleted the deploy key; remove it from the repository too", "project", project)
	}
}

// rotateKey deletes the project's key, makes a new one and reports it as the answer to the request answers. The old
// key stops working at once. The owner must put the new key on the git host. A relay that makes no keys refuses.
func (r *Relay) rotateKey(ctx context.Context, name string, answers int64) {
	reason := r.rotate(ctx, name, answers)
	if reason == "" {
		return
	}
	r.log.Warn("no new deploy key", "project", name, "reason", reason)
	r.report(ctx, gateway.Report{Type: gateway.EventKeyRotationFailed, Project: name, Detail: reason, Answers: answers})
}

// rotate makes the new key and reports it. It gives the reason when it made no key.
func (r *Relay) rotate(ctx context.Context, name string, answers int64) string {
	if !r.cfg.DeployKeys {
		return "the relay makes no deploy keys: deployKeys is off in its config"
	}
	if err := r.refresh(ctx); err != nil {
		return "cannot read the projects: " + err.Error()
	}
	if _, ok := r.project(name); !ok {
		return "the gateway does not list the project for the relay"
	}
	r.removeKey(name)
	pub, err := r.ensureKey(name)
	if err != nil {
		return "cannot make the deploy key: " + err.Error()
	}
	if r.report(ctx, gateway.Report{Type: gateway.EventDeployKey, Project: name, Detail: pub, Answers: answers}) {
		r.mu.Lock()
		r.reported[name] = pub
		r.mu.Unlock()
	}
	return ""
}

// validProject refuses a name from an event that could leave the keys folder.
func validProject(name string) bool { return gateway.ValidName(name) }

// accessReport checks the project's access to its remote and reports the result to the request answers. It reads the
// projects first, so that the check uses the project's repo as it is now.
func (r *Relay) accessReport(ctx context.Context, name string, answers int64) {
	detail := gateway.AccessRefused + ": the gateway does not list the project for the relay"
	if err := r.refresh(ctx); err != nil {
		detail = gateway.AccessRefused + ": cannot read the projects: " + err.Error()
	} else if p, ok := r.project(name); ok {
		detail = r.checkAccess(ctx, p)
	}
	r.log.Info("access checked", "project", name, "result", detail)
	r.report(ctx, gateway.Report{Type: gateway.EventAccessChecked, Project: name, Detail: detail, Answers: answers})
}

// checkAccess reads the remote's branches, then makes a dry-run push of an empty commit to a test branch. The
// remote checks the key's write access for the dry run, but takes nothing.
func (r *Relay) checkAccess(ctx context.Context, p gateway.RelayProject) string {
	if p.Repo == "" {
		return gateway.AccessRefused + ": the project has no repo"
	}
	dir, err := r.repo(ctx, p)
	if err != nil {
		return gateway.AccessRefused + ": " + err.Error()
	}
	if _, err := r.remote(ctx, dir, p, "ls-remote", "--heads", "--end-of-options", p.Repo); err != nil {
		return gateway.AccessRefused + ": " + gitReason(err)
	}
	tree, err := r.git.RunInput(ctx, dir, nil, strings.NewReader(""), "mktree")
	if err != nil {
		return gateway.AccessRefused + ": " + err.Error()
	}
	commit, err := r.git.Run(ctx, dir, "commit-tree", "-m", "switchboard access check", strings.TrimSpace(tree))
	if err != nil {
		return gateway.AccessRefused + ": " + err.Error()
	}
	spec := strings.TrimSpace(commit) + ":" + accessRef
	if _, err := r.remote(ctx, dir, p, "push", "--dry-run", "--quiet", "--no-verify", "--end-of-options", p.Repo, spec); err != nil {
		return gateway.AccessReadOnly + ": " + gitReason(err)
	}
	return gateway.AccessOK
}

// gitReason is the remote's own message of a failed git command, or the error when git wrote none.
func gitReason(err error) string {
	if ge, ok := errors.AsType[*gitx.Error](err); ok {
		return cmp.Or(strings.TrimSpace(ge.Stderr), err.Error())
	}
	return err.Error()
}
