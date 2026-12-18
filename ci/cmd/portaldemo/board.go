package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/portal"
)

// board is the demo's board: its images on main, and the agent branch's change to them.
//
//go:embed board
var board embed.FS

// renderEnv makes this binary the render command of the demo's board kind: it copies the SVG files of its first
// argument, the work tree, to its second, the output folder.
const renderEnv = "PORTALDEMO_RENDER"

// renderIfChild runs the render command and exits, when the demo started this binary as one.
func renderIfChild() {
	if os.Getenv(renderEnv) == "" {
		return
	}
	if err := copySVG(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "render:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func copySVG(src, out string) error {
	files, err := filepath.Glob(filepath.Join(src, "*.svg"))
	if err != nil {
		return err
	}
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // G304: a file of the render's work tree.
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(out, filepath.Base(f)), b, 0o600); err != nil { //nolint:gosec // G703: out is the render's output folder.
			return err
		}
	}
	return nil
}

// boardBranch is the demo board's agent branch.
const boardBranch = "agent/board"

// seedBoard fills a project's bare cache: main with the board, and the branch "agent/board" one commit ahead. It gives
// the two commits.
func seedBoard(ctx context.Context, cache string) ([]string, error) {
	g := gitx.Git{Name: "Demo Agent", Email: "agent@example.invalid"}
	if err := gitx.EnsureBare(ctx, g, cache); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "portaldemo-board-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	env := []string{"GIT_AUTHOR_DATE=2026-01-05T10:00:00Z", "GIT_COMMITTER_DATE=2026-01-05T10:00:00Z"}
	if _, err := g.Run(ctx, work, "init", "--quiet", "-b", "main"); err != nil {
		return nil, err
	}
	var commits []string
	for _, step := range []struct{ dir, branch, message string }{
		{"board/main", "main", "Place U1 and U2"},
		{"board/agent", boardBranch, "Move U2 away from the connector"},
	} {
		if step.branch != "main" {
			if _, err := g.Run(ctx, work, "checkout", "--quiet", "-b", step.branch); err != nil {
				return nil, err
			}
		}
		if err := writeFiles(step.dir, work); err != nil {
			return nil, err
		}
		for _, args := range [][]string{
			{"add", "."},
			{"-c", "user.name=" + g.Name, "-c", "user.email=" + g.Email, "commit", "--quiet", "-m", step.message},
			{"push", "--quiet", cache, step.branch},
		} {
			if _, err := g.RunEnv(ctx, work, env, args...); err != nil {
				return nil, err
			}
		}
		head, err := g.RevParse(ctx, work, "HEAD")
		if err != nil {
			return nil, err
		}
		commits = append(commits, head)
	}
	return commits, nil
}

// writeFiles copies the files of an embedded folder to dir.
func writeFiles(from, dir string) error {
	entries, err := fs.ReadDir(board, from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		b, err := board.ReadFile(from + "/" + e.Name())
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// renderBoard renders the commits through the portal API, as the owner's Render button does, and waits for them.
func renderBoard(ctx context.Context, web, project string, commits []string) error {
	h := map[string]string{portal.HeaderUser: "owner", portal.HeaderRequest: "1"}
	for _, c := range commits {
		if _, _, err := request(ctx, http.MethodPost, web+"/api/v1/projects/"+project+"/renders/"+c, "", h); err != nil {
			return err
		}
	}
	for _, c := range commits {
		// A failed render answers with an error, which request returns.
		for state := ""; state != "ready"; {
			if err := sleep(ctx, 50*time.Millisecond); err != nil {
				return err
			}
			_, b, err := request(ctx, http.MethodGet, web+"/api/v1/projects/"+project+"/renders/"+c, "", h)
			if err != nil {
				return err
			}
			var r struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(b, &r); err != nil {
				return err
			}
			state = r.State
		}
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
