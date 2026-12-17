package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gittest"

	"github.com/Altirix/switchboard/internal/gateway"
)

// jsonString quotes s for a tool's JSON arguments.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// A session writes a .git with a clean filter and core.worktree, and a .gitattributes, with its file tool. The save
// runs no filter, and commits no file from outside the work tree.
func TestASessionCannotSteerTheGatewaysGit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	secret := t.TempDir()
	if err := os.WriteFile(filepath.Join(secret, "relay-secret"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	sid := e.mcp.Open("app", "?branch=agent/evil")
	e.mcp.OK("app", sid, "write", `{"path":"x.txt","content":"x"}`)
	cfg := "[core]\n\tworktree = " + secret + "\n[filter \"x\"]\n\tclean = touch " + marker + "\n"
	e.mcp.OK("app", sid, "write", `{"path":".git/config","content":`+jsonString(cfg)+`}`)
	e.mcp.OK("app", sid, "write", `{"path":".gitattributes","content":"* filter=x\n"}`)
	e.mcp.OK("app", sid, "workspace_save", `{"message":"m"}`)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the session's filter ran in the gateway: %v", err)
	}
	files := gittest.Run(t, e.cache(), "ls-tree", "-r", "--name-only", "refs/heads/agent/evil")
	if files != ".gitattributes\nREADME\nx.txt" {
		t.Errorf("the branch holds %q", files)
	}
	// A work tree that the session made a symbolic link is refused.
	work := filepath.Join(e.sessionDir(sid), "work")
	if err := os.Rename(work, work+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, work); err != nil {
		t.Fatal(err)
	}
	if out, isErr := e.mcp.Call("app", sid, "workspace_save", `{"message":"m"}`); !isErr || !strings.Contains(out, "not a real folder") {
		t.Errorf("save through a symbolic link = %q", out)
	}
}

// After a crash, the gateway reads the branch from the private directory, not from a file in the session's
// directory. A state that names a protected branch parks the session, and the branch does not move.
func TestRecoverTrustsOnlyThePrivateState(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	sid := e.mcp.Open("app", "?branch=agent/crash")
	e.mcp.OK("app", sid, "write", `{"path":"c.txt","content":"c"}`)
	main := gittest.Run(t, e.cache(), "rev-parse", "refs/heads/main")
	e.mcp.OK("app", sid, "write", `{"path":"../workspace.json","content":"{\"branch\":\"main\"}"}`)
	e.mcp.OK("app", sid, "write", `{"path":"../session.json","content":"{}"}`)
	other := e.mcp.Open("app", "?branch=agent/other")
	e.mcp.OK("app", other, "write", `{"path":"d.txt","content":"d"}`)
	if err := os.WriteFile(filepath.Join(e.privateDir(other), "workspace.json"), []byte(`{"branch":"main"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	after, _ := newServer(t, e.state)
	if n, err := after.Recover(); n != 1 || err != nil {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if _, err := after.WaitEvent(ctx, 0, func(ev gateway.Event) bool { return ev.Type == gateway.EventSessionEnd }); err != nil {
		t.Fatal(err)
	}
	if got := e.show("agent/crash", "c.txt"); got != "c" {
		t.Errorf("WIP c.txt = %q", got)
	}
	if got := gittest.Run(t, e.cache(), "rev-parse", "refs/heads/main"); got != main {
		t.Errorf("main moved to %s", got)
	}
	parked := after.Sessions("app")
	if len(parked) != 1 || parked[0].Session != other || !strings.Contains(parked[0].Error, "agent/") {
		t.Errorf("sessions = %+v", parked)
	}
}

// A second writer of a long branch would get a derived name that is too long for the gate. The request is refused.
func TestALongBranchIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, remote(t))
	long := "agent/" + strings.Repeat("a", 194)
	sid := e.mcp.Open("app", "")
	if out, isErr := e.mcp.Call("app", sid, "workspace_checkout", `{"branch":"`+long+`","create":true}`); !isErr || !strings.Contains(out, "at most 193") {
		t.Errorf("checkout of %d characters = %q", len(long), out)
	}
	fits := long[:193]
	first := e.mcp.Open("app", "?branch="+fits)
	e.mcp.OK("app", first, "write", `{"path":"a.txt","content":"1"}`)
	second := e.mcp.Open("app", "?branch="+fits)
	e.mcp.OK("app", second, "write", `{"path":"b.txt","content":"2"}`)
	if out := e.mcp.OK("app", second, "workspace_save", `{"message":"m"}`); !strings.Contains(out, fits+"+") {
		t.Errorf("save of the derived branch = %q", out)
	}
}
