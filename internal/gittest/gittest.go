// Package gittest makes git repositories for tests (docs/testing.md). It runs git through gitx, so each commit has
// the gateway's author and no setting of the host applies.
package gittest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gitx"
)

// Run runs git in dir and gives its output without the white space at its ends. A failure ends the test.
func Run(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	out, err := (gitx.Git{}).Run(tb.Context(), dir, args...)
	if err != nil {
		tb.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// Remote makes a bare repository in a new folder, with one commit of files on main, and gives its path. files maps
// a path in the repository to its content.
func Remote(tb testing.TB, files map[string]string) string {
	tb.Helper()
	dir := tb.TempDir()
	bare, seed := filepath.Join(dir, "remote.git"), filepath.Join(dir, "seed")
	Run(tb, dir, "init", "--quiet", "--bare", bare)
	Run(tb, dir, "init", "--quiet", seed)
	for name, content := range files {
		path := filepath.Join(seed, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	Run(tb, seed, "add", "-A")
	Run(tb, seed, "commit", "--quiet", "-m", "first")
	Run(tb, seed, "push", "--quiet", bare, "HEAD:refs/heads/main")
	return bare
}

// Files gives each path with its own path and a new line as its content.
func Files(paths ...string) map[string]string {
	files := make(map[string]string, len(paths))
	for _, p := range paths {
		files[p] = p + "\n"
	}
	return files
}
