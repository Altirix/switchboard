// Package gitx runs git for the gateway and the relay.
//
// The repositories that it works on can be written by a session, so git must not run anything from them. Each
// command gets an empty global and system config, no hooks, no fsmonitor, no pager, no prompts and no external
// transports. The caller passes repository paths and refs, never options from a client.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Git runs one git executable.
type Git struct {
	// Path is the git executable. Empty means "git" from PATH.
	Path string
	// Name and Email are the author and committer of commits that the gateway makes.
	Name, Email string
}

// safety are the config overrides for every command. They win over the repository's own config.
var safety = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "core.pager=cat",
	"-c", "core.sshCommand=false",
	"-c", "credential.helper=",
	"-c", "protocol.allow=never",
	"-c", "protocol.file.allow=always",
	"-c", "safe.directory=*",
	"-c", "gc.auto=0",
	"-c", "maintenance.auto=false",
	"-c", "commit.gpgSign=false",
	"-c", "tag.gpgSign=false",
	"-c", "transfer.fsckObjects=true",
	"-c", "init.defaultBranch=main",
}

// Error is a failed git command, with its standard error.
type Error struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if len(msg) > 2000 {
		msg = msg[:2000] + "..."
	}
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.Args, " "), e.Err, msg)
}

func (e *Error) Unwrap() error { return e.Err }

// Run runs git in dir and returns its standard output.
func (g Git) Run(ctx context.Context, dir string, args ...string) (string, error) {
	return g.RunEnv(ctx, dir, nil, args...)
}

// RunEnv is Run with more environment variables, such as GIT_SSH_COMMAND for the relay.
func (g Git) RunEnv(ctx context.Context, dir string, extra []string, args ...string) (string, error) {
	path := g.Path
	if path == "" {
		path = "git"
	}
	cmd := exec.CommandContext(ctx, path, append(append([]string{}, safety...), args...)...) //nolint:gosec // G204: the gateway builds the arguments; see the package comment.
	cmd.Dir = dir
	cmd.Env = append(g.env(), extra...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), &Error{Args: args, Stderr: errb.String(), Err: err}
	}
	return out.String(), nil
}

func (g Git) env() []string {
	name, email := g.Name, g.Email
	if name == "" {
		name = "switchboard"
	}
	if email == "" {
		email = "switchboard@localhost"
	}
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/nonexistent",
		"LANG=C",
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=false",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_AUTHOR_NAME=" + name,
		"GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + name,
		"GIT_COMMITTER_EMAIL=" + email,
	}
}

// IsExit reports whether err is a git command that ran and exited with code.
func IsExit(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}

// RevParse gives the commit id of a revision, or "" when it does not exist.
func (g Git) RevParse(ctx context.Context, dir, rev string) (string, error) {
	out, err := g.Run(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if IsExit(err, 1) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}
