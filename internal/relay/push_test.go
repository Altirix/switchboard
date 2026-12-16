package relay

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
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

// paths gives every changed path, and each new link with its target. A long target is not read.
func TestPathsReadsTheLinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := gitx.Git{}
	dir := t.TempDir()
	if _, err := g.Run(ctx, dir, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"in": "a.txt", "out": "/etc/passwd"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	// The file system refuses a target this long, so the link goes straight into the index.
	long, err := g.RunInput(ctx, dir, nil, strings.NewReader(strings.Repeat("x/", 2100)), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.RunSteps(ctx, dir, []string{"add", "--all"}, []string{"update-index", "--add", "--cacheinfo", "120000," + strings.TrimSpace(long) + ",long"},
		[]string{"commit", "--quiet", "-m", "c"}); err != nil {
		t.Fatal(err)
	}
	empty, err := g.RunInput(ctx, dir, nil, strings.NewReader(""), "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{git: g}
	paths, links, err := r.paths(ctx, dir, strings.TrimSpace(empty), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(paths, ",") != "a.txt,in,long,out" {
		t.Errorf("paths = %v", paths)
	}
	want := []gate.Symlink{{Path: "in", Target: "a.txt", Size: 5}, {Path: "long", Size: 4200}, {Path: "out", Target: "/etc/passwd", Size: 11}}
	if !slices.Equal(links, want) {
		t.Errorf("links = %+v", links)
	}
	if _, _, err := r.paths(ctx, dir, "HEAD", "nothing"); err == nil {
		t.Error("a diff with a missing commit must fail")
	}
	if _, err := r.symlink(ctx, dir, "x", strings.Repeat("0", 40)); err == nil {
		t.Error("a missing blob must fail")
	}
}

// A relay that falls behind the gateway's event log sees a gap in the numbers, and looks at every branch again.
func TestARelayThatFallsBehindSyncsEverything(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	projects := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/projects":
			mu.Lock()
			projects++
			mu.Unlock()
			_, _ = io.WriteString(w, "[]")
		case "/v1/events":
			switch req.URL.Query().Get("since") {
			case "5":
				// The log holds events from 20 on: 6 to 19 are gone.
				_, _ = io.WriteString(w, `{"epoch":"e","events":[{"seq":20,"type":"other"}],"last":20}`)
			case "20":
				cancel()
				_, _ = io.WriteString(w, `{"epoch":"e","events":[],"last":20}`)
			default:
				_, _ = io.WriteString(w, `{"epoch":"e","events":[],"last":5}`)
			}
		}
	}))
	defer ts.Close()
	r := &Relay{cfg: Config{Gateway: ts.URL, SyncEvery: gateway.Duration(time.Hour)}, http: ts.Client(), log: slog.New(slog.DiscardHandler), projects: map[string]gateway.RelayProject{}}
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if projects != 2 {
		t.Errorf("the relay read the projects %d times: at start and after the gap", projects)
	}
}
