package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/ci/designreview"
	"github.com/Altirix/switchboard/internal/gittest"
)

const config = `{"base": "HEAD", "themes": ["light"], "boardDirs": ["more-boards"], "outDir": "out", "cacheDir": "cache",
  "sheet": {"panelWidth": 40, "scale": 1, "highlight": "#ff2d7a"},
  "diff": {"cell": 6, "threshold": 40, "merge": 18, "minCells": 2}}`

// root is a folder with the design config and map, and no git repository.
func root(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "design"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"review.config.json": config,
		"screens.json":       `{"screens": [{"id": "overview", "route": "/", "boards": {"desktop": "Overview"}}]}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "design", name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func writePicture(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 40, 40))
	img.Set(1, 1, color.Black)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeLayouts is a fake sheet page: it writes each layout as JSON to its out path.
func writeLayouts(_ context.Context, _ designreview.SheetSettings, sheets []designreview.Layout) error {
	for _, s := range sheets {
		data, err := json.Marshal(s)
		if err != nil {
			return err
		}
		if err := os.WriteFile(s.Out, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// fakeTools take no pictures, and fail the test when the review asks for some. They write sheets as JSON.
func fakeTools(t *testing.T) tools {
	t.Helper()
	return tools{
		shoot: func([]string) designreview.Shooter {
			return func(context.Context, string, string, []string, []string) error {
				t.Error("a picture was taken")
				return nil
			}
		},
		render: func(string) designreview.Renderer { return writeLayouts },
	}
}

func TestComposeWritesEachSheetOfTheFiles(t *testing.T) {
	t.Parallel()
	dir := root(t)
	writePicture(t, filepath.Join(dir, "a.png"))
	sheet := `[{"out": "one.png", "rows": [{"panels": [{"label": "A", "image": "a.png"}]}]},
	  {"out": "two.png", "rows": [{"panels": [{"label": "A", "image": "a.png"}]}]}]`
	if err := os.WriteFile(filepath.Join(dir, "sheet.json"), []byte(sheet), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer

	err := run(t.Context(), []string{"compose", filepath.Join(dir, "sheet.json")}, dir, &out, fakeTools(t))

	want := filepath.Join(dir, "one.png") + "\n" + filepath.Join(dir, "two.png") + "\n"
	if err != nil || out.String() != want {
		t.Fatalf("out %q, err %v", out.String(), err)
	}
	for _, sheet := range []string{"one.png", "two.png"} {
		if _, err := os.Stat(filepath.Join(dir, sheet)); err != nil {
			t.Errorf("sheet %s: %v", sheet, err)
		}
	}
}

func TestReviewPassesTheChoicesOn(t *testing.T) {
	t.Parallel()
	dir := root(t)
	notes := filepath.Join(dir, "notes.json")
	if err := os.WriteFile(notes, []byte(`{"overview": {"changed": "The title moved"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "init", "--quiet")
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "--quiet", "-m", "first")
	var got struct {
		boardDirs []string
		themes    []string
	}
	fake := fakeTools(t)
	fake.shoot = func(dirs []string) designreview.Shooter {
		got.boardDirs = dirs
		return func(_ context.Context, _, shots string, themes, _ []string) error {
			got.themes = themes
			writePicture(t, filepath.Join(shots, "overview.dark.png"))
			return nil
		}
	}
	args := []string{"-no-before", "-screens", "overview", "-themes", "dark", "-notes", notes, "-out", filepath.Join(dir, "sheets")}

	err := run(t.Context(), args, dir, &bytes.Buffer{}, fake)

	if _, statErr := os.Stat(filepath.Join(dir, "sheets", "overview.png")); err != nil || statErr != nil {
		t.Fatalf("err %v, sheet %v", err, statErr)
	}
	if strings.Join(got.boardDirs, ",") != filepath.Join(dir, "more-boards") || strings.Join(got.themes, ",") != "dark" {
		t.Fatalf("board folders %v, themes %v", got.boardDirs, got.themes)
	}
}

func TestRunRefusesBadArguments(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"unknown flag":       {"-x"},
		"a word after flags": {"-no-before", "extra"},
		"unknown theme":      {"-themes", "sepia"},
		"missing notes":      {"-notes", "none.json"},
		"compose no file":    {"compose"},
		"compose bad file":   {"compose", "none.json"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := run(t.Context(), args, root(t), &bytes.Buffer{}, fakeTools(t))

			if err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestRunNeedsTheConfig(t *testing.T) {
	t.Parallel()

	err := run(t.Context(), nil, t.TempDir(), &bytes.Buffer{}, fakeTools(t))

	if err == nil {
		t.Fatal("no error")
	}
}
