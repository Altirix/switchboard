package workspace_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gittest"
)

// These tests hold what a hostile agent sends or leaves in its work tree.

func TestCheckoutRefusesAnUnknownArgument(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")

	out, isErr := e.mcp.Call("app", sid, "workspace_checkout", `{"branch":"agent/x","create":true,"readOnly":false,"x":1}`)

	if !isErr || !strings.Contains(out, "unknown field") {
		t.Errorf("checkout = %q, %v; want an error that names the unknown field", out, isErr)
	}
}

func TestSaveRefusesAMessageOverTheLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "write", `{"path":"a.txt","content":"one"}`)

	out, isErr := e.mcp.Call("app", sid, "workspace_save", `{"message":"`+strings.Repeat("m", 9<<10)+`"}`)

	if !isErr || !strings.Contains(out, "at most") || len(out) > 200 {
		t.Errorf("save = %.200q, %v; want a short error", out, isErr)
	}
}

func TestSaveRefusesANullInTheMessage(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "write", `{"path":"a.txt","content":"one"}`)

	out, isErr := e.mcp.Call("app", sid, "workspace_save", `{"message":"a\u0000b"}`)

	if !isErr || !strings.Contains(out, "at most") {
		t.Errorf("save = %q, %v", out, isErr)
	}
}

// tree makes a work tree with one file of each kind that a session can leave.
func tree(t *testing.T) *os.Root {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(dir), filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestReadFileRefusesWhatIsNotARegularFile(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"pipe", "dir"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := tree(t)

			_, err := workspace.ReadFile(root, name, 100)

			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Errorf("read of %s = %v", name, err)
			}
		})
	}
}

func TestReadFileRefusesAFileOverTheLimit(t *testing.T) {
	t.Parallel()
	root := tree(t)

	_, err := workspace.ReadFile(root, "file", 4)

	if err == nil || !strings.Contains(err.Error(), "larger than 4 bytes") {
		t.Errorf("read = %v", err)
	}
}

func TestReadFileReadsARegularFile(t *testing.T) {
	t.Parallel()
	root := tree(t)

	b, err := workspace.ReadFile(root, "file", 5)

	if err != nil || string(b) != "12345" {
		t.Errorf("read = %q, %v", b, err)
	}
}

func TestReadFileStaysInTheTree(t *testing.T) {
	t.Parallel()
	root := tree(t)

	_, err := workspace.ReadFile(root, "out/x", 5)

	if err == nil {
		t.Error("a link out of the tree must not be read")
	}
}

func TestWriteFileDoesNotBlockOnANamedPipe(t *testing.T) {
	t.Parallel()
	root := tree(t)

	err := workspace.WriteFile(root, "pipe", []byte("x"), 0o600)

	if err == nil {
		t.Error("a write to a named pipe must fail")
	}
}

func TestWriteFileReplacesTheContent(t *testing.T) {
	t.Parallel()
	root := tree(t)

	err := workspace.WriteFile(root, "file", []byte("ab"), 0o600)

	if b, rerr := fs.ReadFile(root.FS(), "file"); err != nil || rerr != nil || string(b) != "ab" {
		t.Errorf("after the write = %q, %v", b, errors.Join(err, rerr))
	}
}

// A session can make a git repository in a folder of its work tree. git runs a process in it when it is a submodule
// of the index, and that process would run the filter of the session's config as the gateway's user.
func TestAGitRepositoryInTheWorkTreeRunsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "")
	e.mcp.OK("app", sid, "write", `{"path":"a.txt","content":"one"}`)
	work, marker := filepath.Join(e.sessionDir(sid), "work"), filepath.Join(t.TempDir(), "ran")
	sub := filepath.Join(work, "sub")
	put := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, work, "init", "--quiet", sub)
	put("sub/f", "a")
	gittest.Run(t, sub, "add", "f")
	gittest.Run(t, sub, "commit", "--quiet", "-m", "x")
	gittest.Run(t, sub, "config", "filter.x.clean", "touch "+marker+"; cat")
	put("sub/.git/info/attributes", "* filter=x\n")
	put(".gitmodules", "[submodule \"s\"]\n\tpath = sub\n\turl = ./s\n\tignore = none\n")
	e.mcp.OK("app", sid, "workspace_save", `{"message":"the repository becomes a submodule"}`)
	put("sub/f", "b") // The same size, so git must run the filter to compare it.
	put("a.txt", "two")

	changed := e.mcp.OK("app", sid, "workspace_save", `{"message":"a change"}`)
	same := e.mcp.OK("app", sid, "workspace_save", `{"message":"no change"}`)
	d, _ := e.inspect("app", sid)

	if !strings.Contains(changed, "Saved") || !strings.Contains(same, "Nothing changed") || d.Changed != 0 {
		t.Errorf("saves = %q, %q; changed files = %d", changed, same, d.Changed)
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the filter of the session's repository ran: %v", err)
	}
}
