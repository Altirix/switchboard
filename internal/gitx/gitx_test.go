package gitx

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, testcmd.Commands{"pre-commit": preCommit, "silent": silent})
	os.Exit(m.Run())
}

// preCommit is the hook of these tests. It writes "ran" in the folder of the hook.
func preCommit([]string) int {
	if err := os.WriteFile(filepath.Join(filepath.Dir(os.Args[0]), "ran"), nil, 0o600); err != nil { //nolint:gosec // G703: the folder of the test's hook.
		return 1
	}
	return 0
}

// silent is a remote that answers nothing: silent FILE writes its process id to FILE, then waits for SIGTERM.
func silent(args []string) int {
	if err := os.WriteFile(args[0], []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return 1
	}
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	<-c
	return 0
}

// shell quotes the arguments of a command line that git runs in a shell.
func shell(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

func TestRunIgnoresTheRepositorysHooksAndConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := Git{Name: "Gate", Email: "gate@example.com"}
	dir := t.TempDir()
	// A hook and a config that a session could write. Neither may run.
	hooks := filepath.Join(dir, "myhooks")
	marker := filepath.Join(hooks, "ran")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	testcmd.Link(t, filepath.Join(hooks, "pre-commit"))
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := g.RunSteps(ctx, dir, []string{"init", "--quiet"}, []string{"config", "core.hooksPath", hooks}, []string{"config", "user.name", "Mallory"},
		[]string{"config", "core.fsmonitor", shell(testcmd.Command(t, "write", marker, ""))}, []string{"add", "f"}, []string{"commit", "--quiet", "-m", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("a hook or fsmonitor ran")
	}
	out, err := g.Run(ctx, dir, "log", "-1", "--format=%an <%ae>|%cn")
	if err != nil || strings.TrimSpace(out) != "Gate <gate@example.com>|Gate" {
		t.Errorf("author = %q, %v", out, err)
	}
	id, err := g.RevParse(ctx, dir, "HEAD")
	if err != nil || len(id) != 40 {
		t.Errorf("RevParse HEAD = %q, %v", id, err)
	}
	if id, err := g.RevParse(ctx, dir, "refs/heads/nothing"); err != nil || id != "" {
		t.Errorf("RevParse of a missing ref = %q, %v", id, err)
	}
}

func TestDefaultsAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := Git{}
	dir := t.TempDir()
	if _, err := g.Run(ctx, dir, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	if out, err := g.Run(ctx, dir, "var", "GIT_AUTHOR_IDENT"); err != nil || !strings.HasPrefix(out, "switchboard <switchboard@localhost>") {
		t.Errorf("default ident = %q, %v", out, err)
	}
	_, err := g.Run(ctx, dir, "nosuchcommand")
	var ge *Error
	if !errors.As(err, &ge) || !IsExit(err, 1) || !strings.Contains(err.Error(), "git nosuchcommand: exit status 1: git: 'nosuchcommand'") {
		t.Errorf("err = %v", err)
	}
	if errors.Unwrap(err) == nil {
		t.Error("Unwrap must give the exit error")
	}
	long := &Error{Args: []string{"x"}, Stderr: strings.Repeat("e", 3000), Err: errors.New("boom")}
	if msg := long.Error(); len(msg) != len("git x: boom: ")+2003 || !strings.HasSuffix(msg, "...") {
		t.Errorf("long stderr gives %d bytes", len(msg))
	}
	exact := &Error{Args: []string{"x"}, Stderr: strings.Repeat("e", 2000), Err: errors.New("boom")}
	if strings.HasSuffix(exact.Error(), "...") {
		t.Error("2000 bytes of stderr must not be cut")
	}
	if IsExit(errors.New("x"), 1) {
		t.Error("IsExit of a plain error")
	}
	if _, err := g.RevParse(ctx, t.TempDir(), "HEAD"); err == nil {
		t.Error("RevParse outside a repository must fail")
	}
	if _, err := (Git{Path: "/nonexistent/git"}).Run(ctx, dir, "status"); err == nil || IsExit(err, 1) {
		t.Errorf("a missing git = %v", err)
	}
	if _, err := g.RunEnv(ctx, dir, []string{"GIT_DIR=/nonexistent"}, "status"); err == nil {
		t.Error("RunEnv must pass the extra environment")
	}
	if err := g.RunSteps(ctx, dir, []string{"nosuchcommand"}, []string{"init", "--quiet", "never"}); err == nil {
		t.Error("RunSteps must stop at the first error")
	} else if _, serr := os.Stat(filepath.Join(dir, "never")); !os.IsNotExist(serr) {
		t.Errorf("RunSteps ran a step after an error: %v", serr)
	}
}

func TestEnsureBare(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := Git{}
	dir := filepath.Join(t.TempDir(), "c.git")
	if err := EnsureBare(ctx, g, dir); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBare(ctx, g, dir); err != nil {
		t.Fatalf("second EnsureBare = %v", err)
	}
	for key, want := range map[string]string{"gc.auto": "0", "receive.denyNonFastForwards": "true", "receive.denyDeletes": "true", "core.bare": "true"} {
		if got, err := g.Run(ctx, dir, "config", key); err != nil || strings.TrimSpace(got) != want {
			t.Errorf("%s = %q, %v", key, got, err)
		}
	}
	if err := EnsureBare(ctx, g, "/proc/switchboard-cannot-write/c.git"); err == nil {
		t.Error("an unwritable folder must fail")
	}
	// A folder in the cache's place that is not a repository.
	bad := filepath.Join(t.TempDir(), "c.git")
	if err := os.MkdirAll(filepath.Join(bad, "junk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBare(ctx, g, bad); err == nil {
		t.Error("a folder that is not a repository must fail")
	}
	if err := EnsureBare(ctx, Git{Path: "/nonexistent/git"}, filepath.Join(t.TempDir(), "c.git")); err == nil {
		t.Error("a missing git must fail")
	}
	// Many callers at once: one makes the repository, and every one gets it.
	many := filepath.Join(t.TempDir(), "c.git")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			if err := EnsureBare(ctx, g, many); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	entries, err := os.ReadDir(filepath.Dir(many))
	if err != nil || len(entries) != 1 {
		t.Errorf("temporary folders must go: %v, %v", entries, err)
	}
}

// A work tree can hold a .git that a session wrote, with a filter and core.worktree. Repo must not read it.
func TestRepoIgnoresAGitFolderInTheWorkTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := Git{}
	root := t.TempDir()
	gitDir, work, other := filepath.Join(root, "git"), filepath.Join(root, "work"), filepath.Join(root, "secret")
	for _, d := range []string{work, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.Run(ctx, root, "init", "--quiet", "--separate-git-dir="+gitDir, work); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "ran")
	evil := filepath.Join(work, ".git")
	if err := os.Remove(evil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, root, "init", "--quiet", evil); err != nil {
		t.Fatal(err)
	}
	cfg := "[core]\n\tworktree = " + other + "\n[filter \"x\"]\n\tclean = touch " + marker + "\n"
	for name, content := range map[string]string{
		filepath.Join(evil, "config"):         cfg,
		filepath.Join(work, ".gitattributes"): "* filter=x\n",
		filepath.Join(work, "f"):              "f",
		filepath.Join(other, "relay-secret"):  "secret",
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := g.Repo(gitDir, work)
	if _, err := r.RunInput(ctx, work, nil, strings.NewReader("."), "add", "--all", "--pathspec-from-file=-"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("the filter of the planted .git ran")
	}
	out, err := r.Run(ctx, work, "ls-files")
	if err != nil || out != ".gitattributes\nf\n" {
		t.Errorf("the index holds %q, %v", out, err)
	}
	// A symbolic link in place of either folder is refused before git runs.
	link := filepath.Join(root, "link")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Git{g.Repo(link, work), g.Repo(gitDir, link), g.Repo(filepath.Join(root, "none"), work)} {
		if _, err := bad.Run(ctx, work, "ls-files"); !errors.Is(err, ErrNotAFolder) {
			t.Errorf("Run with %s, %s: %v", bad.gitDir, bad.workTree, err)
		}
	}
	file := filepath.Join(work, "f")
	if _, err := g.Repo(gitDir, file).Run(ctx, work, "ls-files"); !errors.Is(err, ErrNotAFolder) {
		t.Errorf("a file as the work tree: %v", err)
	}
}

func TestASessionsWorkTreeGetsOnlyTheCommandsThatStartNoGitInIt(t *testing.T) {
	t.Parallel()
	gitDir, work := t.TempDir(), t.TempDir()
	for name, args := range map[string][]string{
		"a commit that looks at the work tree": {"commit", "--all", "-m", "x"},
		"a status that looks into submodules":  {"status", "--porcelain=v1"},
		"a diff of the work tree":              {"diff", "--quiet"},
		"an add with no list of paths":         {"add", "--all"},
		"a command that nobody thought of":     {"submodule", "update"},
		"a commit after an option":             {"-c", "core.bare=false", "commit", "--all", "-m", "x"},
		"an option with no command":            {"-c", "core.bare=false"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Git{}.Repo(gitDir, work).Run(t.Context(), work, args...)

			if !errors.Is(err, ErrTreeCommand) {
				t.Errorf("git %v = %v, want ErrTreeCommand", args, err)
			}
		})
	}
}

func TestASafeCommandForAWorkTreeMayHaveOptionsInFront(t *testing.T) {
	t.Parallel()
	gitDir, work := t.TempDir(), t.TempDir()
	if _, err := (Git{}).Run(t.Context(), work, "init", "--quiet", "--bare", gitDir); err != nil {
		t.Fatal(err)
	}

	out, err := Git{}.Repo(gitDir, work).Run(t.Context(), work, "-c", "core.bare=false", "-c", "core.quotePath=false", "ls-files")

	if out != "" || err != nil {
		t.Errorf("ls-files of an empty repository = %q, %v", out, err)
	}
}

func TestAnErrorHidesTheTokenInAnAddress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// The safety options allow no https, so git fails at once and names the address.
	_, err := Git{}.Run(context.Background(), dir, "ls-remote", "--end-of-options", "https://user:s3cret-token@example.invalid/x.git")

	if err == nil {
		t.Fatal("ls-remote of a refused transport must fail")
	}
	for _, text := range []string{err.Error(), Reason(err)} {
		if strings.Contains(text, "s3cret-token") || strings.Contains(text, "user:") {
			t.Errorf("the error shows the token: %s", text)
		}
	}
	if !strings.Contains(err.Error(), "https://example.invalid/x.git") {
		t.Errorf("the error no longer names the address: %s", err)
	}
}

func TestAnErrorHidesATokenThatIsCutOrHoldsAnAt(t *testing.T) {
	t.Parallel()
	for name, parts := range map[string][2]string{
		"the cut is in the token": {strings.Repeat("x", 1980) + " ", "s3cret-word"},
		"an @ in the token":       {"", "a@s3cret-word"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := &Error{Stderr: parts[0] + "https://user:" + parts[1] + "@example.invalid/x.git", Err: errors.New("exit status 128")}

			for _, text := range []string{err.Error(), Reason(err)} {
				if strings.Contains(text, "user") || strings.Contains(text, "s3cret") {
					t.Errorf("the error shows the token: %s", text)
				}
			}
		})
	}
}

func TestReasonIsWhatGitWrote(t *testing.T) {
	t.Parallel()
	failed := errors.New("exit status 128")

	wrote := Reason(&Error{Args: []string{"fetch"}, Stderr: "fatal: no such ref\n", Err: failed})
	silent := Reason(&Error{Args: []string{"fetch"}, Err: failed})

	if wrote != "fatal: no such ref" || !strings.Contains(silent, "exit status 128") {
		t.Errorf("Reason = %q, and %q when git wrote nothing", wrote, silent)
	}
}

func TestReasonIsTheErrorWhenGitWroteNothing(t *testing.T) {
	t.Parallel()
	err := errors.New("boom")

	reason := Reason(err)

	if reason != "boom" {
		t.Errorf("Reason = %q", reason)
	}
}

func TestACancelledCommandEndsTheRemoteItStarted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var pid string
	started := make(chan struct{})
	go func() {
		defer close(started)
		// The remote makes the file before it writes its pid in it.
		waitUntil(t, "the remote to start", func() bool { pid = readPID(pidFile); return pid != "" })
		cancel()
	}()

	_, err := Git{}.Run(ctx, dir, "-c", "protocol.ssh.allow=always", "-c", "core.sshCommand="+shell(testcmd.Command(t, "silent", pidFile)),
		"ls-remote", "--end-of-options", "ssh://example.invalid/x.git")

	if err == nil {
		t.Fatal("a cancelled command must fail")
	}
	<-started
	waitUntil(t, "the remote to end", func() bool { return ended(pid) })
}

// readPID gives the pid in the remote's file, or "" while the file has none.
func readPID(path string) string {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test.
	if _, perr := strconv.Atoi(string(b)); err != nil || perr != nil {
		return ""
	}
	return string(b)
}

// ended reports whether the process pid has ended: it is gone, or a zombie that waits for its parent.
func ended(pid string) bool {
	stat, err := os.ReadFile("/proc/" + pid + "/stat") //nolint:gosec // G304: the process file of the test's remote.
	if err != nil {
		return true
	}
	_, after, _ := strings.Cut(string(stat), ") ")
	return strings.HasPrefix(after, "Z")
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Errorf("timed out waiting for %s", what)
			return
		}
		<-time.After(10 * time.Millisecond)
	}
}

func TestStreamWritesTheOutput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	g := Git{}
	if _, err := g.Run(ctx, dir, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	id, err := g.RunInput(ctx, dir, nil, strings.NewReader("content\n"), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder

	err = g.Stream(ctx, dir, strings.NewReader(id), &out, "cat-file", "--batch=%(objecttype)")

	if err != nil || out.String() != "blob\ncontent\n\n" {
		t.Errorf("Stream = %q, %v", out.String(), err)
	}
}
