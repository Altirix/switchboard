package relay

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
)

// A branch name that the gate does not accept gets a refusal, so the session that waits for a report gets one.
func TestPushRefusesOtherBranches(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	r := &Relay{cfg: Config{StateDir: state}}
	for _, b := range []string{"main", "agent/../x", "release/1", "agent/" + strings.Repeat("a", 195) + "+abcdef"} {
		commit, refusal, err := r.push(context.Background(), gateway.RelayProject{Name: "app"}, b)
		if commit != "" || !strings.Contains(refusal, "(wrong-branch)") || err != nil {
			t.Errorf("push(%q) = %q, %q, %v", b, commit, refusal, err)
		}
	}
	if entries, _ := os.ReadDir(state); len(entries) != 0 {
		t.Errorf("the relay made %d entries for branches it does not push", len(entries))
	}
}

func TestRemoteUsesTheSSHCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	all, app := filepath.Join(dir, "all"), filepath.Join(dir, "app")
	r := &Relay{cfg: Config{SSHCommand: "touch " + all + "; false", SSHCommands: map[string]string{"app": "touch " + app + "; false"}}, git: gitx.Git{}}
	for _, name := range []string{"app", "other"} {
		if _, err := r.remote(context.Background(), dir, gateway.RelayProject{Name: name}, "ls-remote", "ssh://example.invalid/x.git"); err == nil {
			t.Errorf("%s: ls-remote through a failing ssh command must fail", name)
		}
	}
	for _, f := range []string{all, app} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("the ssh command did not run: %v", err)
		}
	}
	// Without an ssh command, the relay adds none: gitx's "false" stays, so ssh remotes do not work.
	plain := &Relay{git: gitx.Git{}}
	out, _ := plain.remote(context.Background(), dir, gateway.RelayProject{Name: "app"}, "config", "--show-scope", "--get-all", "core.sshCommand")
	if out != "command\tfalse\n" {
		t.Errorf("core.sshCommand = %q", out)
	}
}
