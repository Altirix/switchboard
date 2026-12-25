// Package gitx runs git for the gateway and the relay.
//
// The repositories that it works on can be written by a session, so git must not run anything from them. Each
// command gets an empty global and system config, no hooks, no fsmonitor, no pager, no prompts and no external
// transports. The caller passes repository paths and refs, never options from a client.
//
// A session's work tree has no git folder in it. The git folder is outside what the session can write, and Repo
// names both folders on every command, so git never reads a .git that the session made (docs/design.md, section
// 5.3).
package gitx

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
)

// Git runs one git executable.
type Git struct {
	// Path is the git executable. Empty means "git" from PATH.
	Path string
	// Name and Email are the author and committer of commits that the gateway makes.
	Name, Email string
	// gitDir and workTree are set by Repo.
	gitDir, workTree string
}

// Repo gives g for the repository with the git folder gitDir and the work tree workTree. Each command then gets
// GIT_DIR and GIT_WORK_TREE, so git does not look for a repository in the command's folder and ignores
// core.worktree. Before each command, both folders must be real folders, not symbolic links. Only treeCommands run.
func (g Git) Repo(gitDir, workTree string) Git {
	g.gitDir, g.workTree = gitDir, workTree
	return g
}

// ErrNotAFolder says that the git folder or the work tree is missing or is a symbolic link.
var ErrNotAFolder = errors.New("not a real folder")

// treeCommands are the commands that may run with a session's work tree, each with the argument that it must have.
// The session can make a git repository in its work tree. Other commands, such as commit, or status without this
// argument, start a git process in there, and that process obeys the config of the session's repository.
var treeCommands = map[string]string{
	"add":            "--pathspec-from-file=-", // The caller leaves out the submodules.
	"checkout":       "--quiet",                // Only the first one, before the session has the work tree.
	"checkout-index": "",
	"commit-tree":    "",
	"config":         "",
	"diff":           "--cached",
	"log":            "",
	"ls-files":       "",
	"read-tree":      "",
	"remote":         "",
	"rev-parse":      "",
	"status":         "--ignore-submodules=all",
	"symbolic-ref":   "",
	"update-ref":     "",
	"write-tree":     "",
}

// ErrTreeCommand refuses a command that is not safe with a session's work tree.
var ErrTreeCommand = errors.New("this git command may not run in a session's work tree")

func (g Git) checkRepo(args []string) error {
	if g.gitDir == "" {
		return nil
	}
	command := args
	for len(command) > 2 && command[0] == "-c" {
		command = command[2:]
	}
	if need, ok := treeCommands[command[0]]; !ok || need != "" && !slices.Contains(command, need) {
		return ErrTreeCommand
	}
	for _, dir := range []string{g.gitDir, g.workTree} {
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s: %w", dir, errors.Join(ErrNotAFolder, err))
		}
	}
	return nil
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
	return fmt.Sprintf("git %s: %v: %s", redact(strings.Join(e.Args, " ")), e.Err, e.brief())
}

func (e *Error) Unwrap() error { return e.Err }

// brief gives the start of what git wrote to standard error. It redacts before it cuts, so that a cut cannot part a
// token from its address.
func (e *Error) brief() string {
	msg := redact(strings.TrimSpace(e.Stderr))
	if len(msg) > 2000 {
		msg = msg[:2000] + "..."
	}
	return msg
}

// Reason gives what git wrote to standard error for a failed command, such as a remote's own message, or the error
// when git wrote nothing.
func Reason(err error) string {
	if ge, ok := errors.AsType[*Error](err); ok && ge.brief() != "" {
		return ge.brief()
	}
	return err.Error()
}

// userinfo matches the user and password of an http or https address, such as a token in a remote's address. A
// password may hold an "@".
var userinfo = regexp.MustCompile(`(?i)(https?://)[^/\s]+@`)

// redact removes the user and password from each http or https address in s, so that an error does not show a
// token to a log or a client.
func redact(s string) string { return userinfo.ReplaceAllString(s, "$1") }

// Run runs git in dir and returns its standard output.
func (g Git) Run(ctx context.Context, dir string, args ...string) (string, error) {
	return g.RunEnv(ctx, dir, nil, args...)
}

// RunEnv is Run with more environment variables, such as GIT_SSH_COMMAND for the relay.
func (g Git) RunEnv(ctx context.Context, dir string, extra []string, args ...string) (string, error) {
	return g.RunInput(ctx, dir, extra, nil, args...)
}

// RunInput is RunEnv with standard input, such as object ids for cat-file --batch-check.
func (g Git) RunInput(ctx context.Context, dir string, extra []string, stdin io.Reader, args ...string) (string, error) {
	var out bytes.Buffer
	err := g.run(ctx, dir, extra, stdin, &out, args)
	return out.String(), err
}

// Stream runs git in dir with standard input, and writes its standard output to stdout, for output too large to hold,
// such as blobs.
func (g Git) Stream(ctx context.Context, dir string, stdin io.Reader, stdout io.Writer, args ...string) error {
	return g.run(ctx, dir, nil, stdin, stdout, args)
}

// run runs one git command. git runs in its own process group: when ctx ends, the whole group is killed, so a child
// of git, such as ssh to a remote that does not answer, does not hold the command open. A child that left the group
// gets 5 seconds to close git's output.
func (g Git) run(ctx context.Context, dir string, extra []string, stdin io.Reader, stdout io.Writer, args []string) error {
	if err := g.checkRepo(args); err != nil {
		return &Error{Args: args, Err: err}
	}
	// The gateway builds the arguments; see the package comment.
	cmd := guard.Command(ctx, append(g.Env(), extra...), g.Executable(), Args(args...)...)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout = stdin, stdout
	var errb bytes.Buffer
	cmd.Stderr = &errb
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return &Error{Args: args, Stderr: errb.String(), Err: err}
	}
	return nil
}

// RunSteps runs git commands in dir one after the other. It stops at the first error.
func (g Git) RunSteps(ctx context.Context, dir string, steps ...[]string) error {
	for _, args := range steps {
		if _, err := g.Run(ctx, dir, args...); err != nil {
			return err
		}
	}
	return nil
}

// Args gives git's arguments with the safety options first, for a caller that starts git itself.
func Args(args ...string) []string {
	return append(append([]string{}, safety...), args...)
}

// Executable gives the git executable.
func (g Git) Executable() string { return cmp.Or(g.Path, "git") }

// Env gives the clean environment of every git command, for a caller that starts git itself.
func (g Git) Env() []string {
	name, email := cmp.Or(g.Name, "switchboard"), cmp.Or(g.Email, "switchboard@localhost")
	env := []string{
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
	if g.gitDir != "" {
		env = append(env, "GIT_DIR="+g.gitDir, "GIT_WORK_TREE="+g.workTree)
	}
	return env
}

// IsExit reports whether err is a git command that ran and exited with code.
func IsExit(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}

// IsAncestor reports whether commit a is an ancestor of commit b, or the same commit.
func (g Git) IsAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	_, err := g.Run(ctx, dir, "merge-base", "--is-ancestor", "--end-of-options", a, b)
	if IsExit(err, 1) {
		return false, nil
	}
	return err == nil, err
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

// EnsureBare makes a bare repository at dir when none is there, for a project's cache. It turns off automatic gc: a
// prune could remove objects that a session clone reads through alternates (docs/design.md, section 5.3). It
// refuses deletes and updates that are not fast-forwards. Two callers at once are safe: one makes it.
func EnsureBare(ctx context.Context, g Git, dir string) error {
	if isRepo(dir) {
		return nil
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	tmp, err := os.MkdirTemp(parent, ".cache-*")
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	steps := [][]string{{"init", "--bare", "--quiet", "."}}
	for _, kv := range [][2]string{{"gc.auto", "0"}, {"gc.pruneExpire", "never"}, {"receive.denyNonFastForwards", "true"}, {"receive.denyDeletes", "true"}, {"core.logAllRefUpdates", "true"}} {
		steps = append(steps, []string{"config", kv[0], kv[1]})
	}
	if err := g.RunSteps(ctx, tmp, steps...); err != nil {
		return err
	}
	// When the rename fails because another caller made the cache first, that cache serves.
	if err := os.Rename(tmp, dir); err != nil && !isRepo(dir) {
		return fmt.Errorf("cache: %w", err)
	}
	return nil
}

func isRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "HEAD"))
	return err == nil
}

// CheckRepo refuses an empty repo, and a repo on this host that is not a plain absolute path or that is inside root,
// where one project could read the repository of another. As git tells them apart, a repo is on this host when it is
// a file:// address, or has no "://" and no "host:" before its first "/".
func CheckRepo(repo, root string) error {
	path, file := strings.CutPrefix(repo, "file://")
	colon, slash := strings.IndexByte(repo, ':'), strings.IndexByte(repo, '/')
	switch {
	case repo == "":
		return errors.New("the project has no repo")
	case !file && (strings.Contains(repo, "://") || colon > 0 && (slash < 0 || colon < slash)):
		return nil
	case !filepath.IsAbs(path) || strings.Contains(path, "%"):
		return fmt.Errorf("repo %q: a repo on this host must be a plain absolute path", repo)
	}
	if rel, _ := filepath.Rel(realPath(root), realPath(path)); rel != ".." && !strings.HasPrefix(rel, "../") {
		return fmt.Errorf("repo %q is in the state folder", repo)
	}
	return nil
}

// realPath is path with its symbolic links resolved, or path when it does not exist.
func realPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}
