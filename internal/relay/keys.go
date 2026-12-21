package relay

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/sshkey"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// This file is the relay's deploy keys (docs/design.md, section 14b). With deployKeys on, the relay makes an
// ed25519 key for each project in <stateDir>/keys, mode 0600, named by the project's ID. It reports only the public
// key to the gateway. The private key never leaves the relay's state folder. A key whose project is gone is deleted
// at the next look at the projects, so a new project with the same name never gets it.

// accessRef is the branch that the access check's dry-run push names. Nothing is pushed.
const accessRef = "refs/heads/switchboard-access-check"

func (r *Relay) keyDir() string { return filepath.Join(r.cfg.StateDir, "keys") }

// keyPath is the private key of a project. The ID is checked in refresh, so it is a plain file name.
func (r *Relay) keyPath(p relayapi.Project) string { return filepath.Join(r.keyDir(), p.ID) }

// sshCommand gives the ssh command of a project: its own from sshCommands, else the base command with the project's
// deploy key when the relay makes keys, else the base command.
func (r *Relay) sshCommand(p relayapi.Project) string {
	if s, ok := r.cfg.SSHCommands[p.Name]; ok {
		return s
	}
	if !r.cfg.DeployKeys {
		return r.cfg.SSHCommand
	}
	// The state folder has no quote, so the path needs no other escape in the shell that runs core.sshCommand.
	return cmp.Or(r.cfg.SSHCommand, "ssh") + " -i '" + r.keyPath(p) + "' -o IdentitiesOnly=yes"
}

// ensureKey gives the project's public key, and makes the key pair when there is none.
func (r *Relay) ensureKey(p relayapi.Project) (string, error) {
	path := r.keyPath(p)
	if b, err := os.ReadFile(path + ".pub"); err == nil { //nolint:gosec // G304: the path is in the relay's state folder.
		return strings.TrimSpace(string(b)), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	priv, pub, err := sshkey.Generate("switchboard-" + p.Name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(r.keyDir(), 0o700); err != nil {
		return "", err
	}
	// WriteFile makes the file with mode 0600.
	if err := guard.WriteFile(path, priv); err != nil {
		return "", err
	}
	// The public key comes last: a public key file says that the pair is there.
	if err := guard.WriteFile(path+".pub", []byte(pub+"\n")); err != nil {
		return "", err
	}
	r.log.Info("made a deploy key", "project", p.Name)
	return pub, nil
}

// reconcileKeys makes the keys folder match the projects. A key of a version that named keys by project name gets
// the project's ID. A key of no listed project is deleted. With deployKeys off, every key goes.
func (r *Relay) reconcileKeys(projects map[string]relayapi.Project) {
	keep := map[string]bool{}
	for _, p := range projects {
		if !r.cfg.DeployKeys {
			break
		}
		keep[p.ID], keep[p.ID+".pub"] = true, true
		old := filepath.Join(r.keyDir(), p.Name)
		if _, err := os.Stat(r.keyPath(p)); errors.Is(err, fs.ErrNotExist) && old != r.keyPath(p) {
			_ = os.Rename(old, r.keyPath(p))
			_ = os.Rename(old+".pub", r.keyPath(p)+".pub")
		}
	}
	files, _ := os.ReadDir(r.keyDir())
	for _, f := range files {
		if keep[f.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(r.keyDir(), f.Name())); err != nil {
			r.log.Warn("cannot delete a deploy key", "file", f.Name(), "error", err.Error())
			continue
		}
		if !strings.HasSuffix(f.Name(), ".pub") {
			r.log.Info("deleted the deploy key of a project that is gone; remove it from the repository too", "file", f.Name())
		}
	}
}

// reportKeys makes each project's key when it is missing, and reports the keys that the gateway does not have yet.
func (r *Relay) reportKeys(ctx context.Context) {
	if !r.cfg.DeployKeys {
		return
	}
	for _, p := range r.projectList() {
		pub, err := r.ensureKey(p)
		if err != nil {
			r.log.Warn("cannot make the deploy key", "project", p.Name, "error", err.Error())
			continue
		}
		r.mu.Lock()
		seen := r.reported[p.Name] == pub
		r.mu.Unlock()
		if !seen {
			r.reportKey(ctx, p.Name, pub, 0)
		}
	}
}

// reportKey reports a public key, as the answer to the command with the ID command, or 0.
func (r *Relay) reportKey(ctx context.Context, name, pub string, command int64) bool {
	ok := r.report(ctx, relayapi.Report{Type: relayapi.ReportDeployKey, Project: name, Detail: pub, Command: command})
	if ok {
		r.mu.Lock()
		r.reported[name] = pub
		r.mu.Unlock()
	}
	return ok
}

// rotateKey deletes the project's key, makes a new one and reports it as the answer to the command. The old key
// stops working at once. The owner must put the new key on the git host. A relay that makes no keys refuses.
func (r *Relay) rotateKey(ctx context.Context, name string, command int64) bool {
	if err := r.refresh(ctx); err != nil {
		return r.rotationFailed(ctx, name, command, "cannot read the projects: "+err.Error())
	}
	p, ok := r.project(name)
	switch {
	case !r.cfg.DeployKeys:
		return r.rotationFailed(ctx, name, command, "the relay makes no deploy keys: deployKeys is off in its config")
	case !ok:
		return r.rotationFailed(ctx, name, command, "the gateway does not list the project for the relay")
	}
	for _, f := range []string{r.keyPath(p), r.keyPath(p) + ".pub"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return r.rotationFailed(ctx, name, command, "cannot delete the old deploy key: "+err.Error())
		}
	}
	pub, err := r.ensureKey(p)
	if err != nil {
		return r.rotationFailed(ctx, name, command, "cannot make the deploy key: "+err.Error())
	}
	return r.reportKey(ctx, name, pub, command)
}

func (r *Relay) rotationFailed(ctx context.Context, name string, command int64, reason string) bool {
	r.log.Warn("no new deploy key", "project", name, "reason", reason)
	return r.report(ctx, relayapi.Report{Type: relayapi.ReportRotationFailed, Project: name, Detail: reason, Command: command})
}

// accessReport checks the project's access to its remote and reports the result as the answer to the command. It
// reads the projects first, so that the check uses the project's repo as it is now.
func (r *Relay) accessReport(ctx context.Context, name string, command int64) bool {
	detail := relayapi.AccessRefused + ": the gateway does not list the project for the relay"
	if err := r.refresh(ctx); err != nil {
		detail = relayapi.AccessRefused + ": cannot read the projects: " + err.Error()
	} else if p, ok := r.project(name); ok {
		detail = r.checkAccess(ctx, p)
	}
	r.log.Info("access checked", "project", name, "result", detail)
	return r.report(ctx, relayapi.Report{Type: relayapi.ReportAccessChecked, Project: name, Detail: detail, Command: command})
}

// checkAccess reads the remote's branches, then makes a dry-run push of an empty commit to a test branch. The
// remote checks the key's write access for the dry run, but takes nothing.
func (r *Relay) checkAccess(ctx context.Context, p relayapi.Project) string {
	dir, err := r.repo(ctx, p)
	if err != nil {
		return relayapi.AccessRefused + ": " + err.Error()
	}
	if err := r.remote(ctx, dir, p, []string{"ls-remote", "--heads"}); err != nil {
		return relayapi.AccessRefused + ": " + gitx.Reason(err)
	}
	tree, err := r.emptyTree(ctx, dir)
	if err != nil {
		return relayapi.AccessRefused + ": " + err.Error()
	}
	commit, err := r.git.Run(ctx, dir, "commit-tree", "-m", "switchboard access check", tree)
	if err != nil {
		return relayapi.AccessRefused + ": " + err.Error()
	}
	if err := r.remote(ctx, dir, p, []string{"push", "--dry-run", "--quiet", "--no-verify"}, strings.TrimSpace(commit)+":"+accessRef); err != nil {
		return relayapi.AccessReadOnly + ": " + gitx.Reason(err)
	}
	return relayapi.AccessOK
}
