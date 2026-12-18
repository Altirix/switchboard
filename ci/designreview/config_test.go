package designreview_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/ci/designreview"
)

func TestTheRepositoryConfigLoads(t *testing.T) {
	t.Parallel()

	_, err := designreview.LoadConfig(filepath.Join("..", "..", "design", "review.config.json"))
	if err != nil {
		t.Fatal(err)
	}
}

const goodConfig = `{"base": "origin/main", "themes": ["light", "dark"], "boardDirs": [], "outDir": "out", "cacheDir": "cache",
  "sheet": {"panelWidth": 720, "scale": 1, "highlight": "#ff2d7a"},
  "diff": {"cell": 6, "threshold": 40, "merge": 18, "minCells": 2}}`

func TestLoadConfigRefusesABadConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, change := range map[string][2]string{
		"no base":          {`"base": "origin/main"`, `"base": ""`},
		"no theme":         {`["light", "dark"]`, `[]`},
		"unknown theme":    {`["light", "dark"]`, `["light", "sepia"]`},
		"no panel width":   {`"panelWidth": 720`, `"panelWidth": 0`},
		"no scale":         {`"scale": 1`, `"scale": 0`},
		"short highlight":  {`"#ff2d7a"`, `"#f27"`},
		"highlight no hex": {`"#ff2d7a"`, `"#gg2d7a"`},
		"no cell":          {`"cell": 6`, `"cell": 0`},
		"no min cells":     {`"minCells": 2`, `"minCells": 0`},
		"not JSON":         {goodConfig, `{`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
			if err := os.WriteFile(path, []byte(strings.Replace(goodConfig, change[0], change[1], 1)), 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := designreview.LoadConfig(path)

			if err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestPathIsRelativeToTheRoot(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{"out": "/repo/out", "/elsewhere/boards": "/elsewhere/boards"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			got := designreview.Path("/repo", path)

			if got != want {
				t.Fatalf("Path(%q) = %q, want %q", path, got, want)
			}
		})
	}
}
