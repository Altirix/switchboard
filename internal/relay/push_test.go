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

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/testcmd"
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
		if err := r.remote(context.Background(), dir, gateway.RelayProject{Name: name, Repo: "ssh://example.invalid/x.git"}, []string{"ls-remote"}); err == nil {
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
	if err := plain.remote(context.Background(), dir, gateway.RelayProject{Name: "app", Repo: "ssh://example.invalid/x.git"}, []string{"ls-remote"}); err == nil {
		t.Error("an ssh remote without an ssh command must fail")
	}
}

// A remote that never answers fails the command when the relay's time for it ends, so it cannot stop the relay.
func TestARemoteThatDoesNotAnswerTimesOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := &Relay{cfg: Config{SSHCommand: strings.Join(testcmd.Command(t, "silent"), " ")}, git: gitx.Git{}, remoteWait: 100 * time.Millisecond}

	err := r.remote(context.Background(), dir, gateway.RelayProject{Name: "app", Repo: "ssh://example.invalid/x.git"}, []string{"ls-remote"})

	if err == nil {
		t.Error("ls-remote of a remote that does not answer must fail")
	}
}

// A path whose new mode is a submodule's commit is a gitlink. A deleted one is not.
func TestParseRawFindsTheGitlinks(t *testing.T) {
	t.Parallel()
	id := "1111111111111111111111111111111111111111"
	zeroID := strings.Repeat("0", 40)
	out := ":000000 160000 " + zeroID + " " + id + " A\x00lib\x00:160000 000000 " + id + " " + zeroID + " D\x00old\x00" +
		"commit " + id + "\x00\n::100644 100644 160000 " + id + " " + id + " " + id + " MM\x00sub\x00"

	branch, commits, err := parseRaw(out)

	if err != nil || !slices.Equal(branch.Gitlinks, []string{"lib"}) || len(commits) != 1 || !slices.Equal(commits[0].Gitlinks, []string{"sub"}) {
		t.Errorf("branch %+v, commits %+v, %v", branch, commits, err)
	}
}

// changes gives every changed path, and each new link with its target. A long target is not read.
func TestChangesReadsTheLinks(t *testing.T) {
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
	// The file system refuses targets this long, so the links go straight into the index. "edge" has the longest
	// target that the relay reads, and "long" one byte more.
	steps := [][]string{{"add", "--all"}}
	for name, target := range map[string]string{"edge": strings.Repeat("x/", gate.MaxSymlinkTarget/2), "long": strings.Repeat("x/", gate.MaxSymlinkTarget/2) + "x"} {
		id, err := g.RunInput(ctx, dir, nil, strings.NewReader(target), "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		steps = append(steps, []string{"update-index", "--add", "--cacheinfo", "120000," + strings.TrimSpace(id) + "," + name})
	}
	if err := g.RunSteps(ctx, dir, append(steps, []string{"commit", "--quiet", "-m", "c"})...); err != nil {
		t.Fatal(err)
	}
	empty, err := g.RunInput(ctx, dir, nil, strings.NewReader(""), "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{git: g}
	branch, commits, err := r.changes(ctx, dir, strings.TrimSpace(empty), "HEAD", 10)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(branch.Paths, ",") != "a.txt,edge,in,long,out" {
		t.Errorf("paths = %v", branch.Paths)
	}
	checkID(t, g, dir, branch.IDs, len(branch.Paths))
	want := []gate.Symlink{
		{Path: "edge", Target: strings.Repeat("x/", gate.MaxSymlinkTarget/2), Size: gate.MaxSymlinkTarget},
		{Path: "in", Target: "a.txt", Size: 5},
		{Path: "long", Size: gate.MaxSymlinkTarget + 1},
		{Path: "out", Target: "/etc/passwd", Size: 11},
	}
	if !slices.Equal(branch.Symlinks, want) {
		t.Errorf("links = %+v", branch.Symlinks)
	}
	// The first commit is a root: its change is against the empty tree.
	head, err := g.RevParse(ctx, dir, "HEAD")
	if err != nil || len(commits) != 1 || !slices.Equal(commits[0].Symlinks, want) || commits[0].ID != head {
		t.Errorf("commits = %+v, HEAD is %s (%v)", commits, head, err)
	}
	// One changed path is one entry of two fields.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := g.RunSteps(ctx, dir, []string{"add", "a.txt"}, []string{"commit", "--quiet", "-m", "d"}); err != nil {
		t.Fatal(err)
	}
	if branch, _, err := r.changes(ctx, dir, "HEAD~1", "HEAD", 10); err != nil || !slices.Equal(branch.Paths, []string{"a.txt"}) || branch.Symlinks != nil {
		t.Errorf("one change: %+v, %v", branch, err)
	}
	if _, _, err := r.changes(ctx, dir, "HEAD", "nothing", 10); err == nil {
		t.Error("a diff with a missing commit must fail")
	}
}

func TestAMissingLinkBlobFails(t *testing.T) {
	t.Parallel()
	g := gitx.Git{}
	dir := t.TempDir()
	if _, err := g.Run(t.Context(), dir, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	missing := gate.Change{IDs: map[string]string{"x": strings.Repeat("0", 40)}, Symlinks: []gate.Symlink{{Path: "x"}}}

	err := (&Relay{git: g}).links(t.Context(), dir, []*gate.Change{&missing})

	if err == nil {
		t.Error("a missing blob must fail")
	}
}

// A relay that falls behind the gateway's event log sees a gap in the numbers, and looks at every branch again. The
// next number, or no event, is no gap.
func TestARelayThatFallsBehindSyncsEverything(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		events string
		syncs  int
	}{
		{`[{"seq":7,"type":"other"}]`, 2},
		{`[{"seq":20,"type":"other"}]`, 2},
		{`[{"seq":6,"type":"other"}]`, 1},
		{`[]`, 1},
	} {
		if got := relayRun(t, tt.events); got != tt.syncs {
			t.Errorf("after events %s from 5, the relay read the projects %d times, want %d", tt.events, got, tt.syncs)
		}
	}
}

// relayRun runs a relay against a fake gateway. The relay reads to event 5, then gets events. It stops at its next
// read. relayRun gives the number of syncs of every project.
func relayRun(t *testing.T, events string) int {
	t.Helper()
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
				_, _ = io.WriteString(w, `{"epoch":"e","events":`+events+`,"last":30}`)
			case "30":
				cancel()
				_, _ = io.WriteString(w, `{"epoch":"e","events":[],"last":30}`)
			default:
				_, _ = io.WriteString(w, `{"epoch":"e","events":[],"last":5}`)
			}
		}
	}))
	defer ts.Close()
	r := &Relay{cfg: Config{Gateway: ts.URL, SyncEvery: conf.Duration(time.Hour)}, http: ts.Client(), log: slog.New(slog.DiscardHandler), projects: map[string]gateway.RelayProject{}}
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return projects
}

// checkID checks the object id of a.txt, and that each path has an id.
func checkID(t *testing.T, g gitx.Git, dir string, ids map[string]string, paths int) {
	t.Helper()
	blob, err := g.Run(t.Context(), dir, "rev-parse", "HEAD:a.txt")
	if err != nil || ids["a.txt"] != strings.TrimSpace(blob) || len(ids) != paths {
		t.Errorf("ids = %v, a.txt is %s (%v)", ids, blob, err)
	}
}
