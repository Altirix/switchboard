package designreview_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Altirix/switchboard/ci/designreview"
)

// touch makes the files under root, with their folders.
func touch(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		path := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	regular = "internal/portal/static/fonts/pragmasevka-regular.woff2"
	bold    = "internal/portal/static/fonts/pragmasevka-bold.woff2"
)

func TestFindFontsTakesThePortalFonts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	touch(t, root, regular, bold)

	fonts, err := designreview.FindFonts(root)

	want := designreview.Fonts{Regular: filepath.Join(root, regular), Bold: filepath.Join(root, bold)}
	if err != nil || fonts != want {
		t.Fatalf("fonts %+v, err %v", fonts, err)
	}
}

func TestFindFontsNeedsBothFonts(t *testing.T) {
	t.Parallel()
	for name, files := range map[string][]string{"no bold": {regular}, "no regular": {bold}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			touch(t, root, files...)

			_, err := designreview.FindFonts(root)

			if err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestFindFontsFindsTheFontsOfThisRepository(t *testing.T) {
	t.Parallel()

	_, err := designreview.FindFonts(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
}

func TestChromiumNeedsTheFonts(t *testing.T) {
	t.Parallel()
	render := designreview.Chromium(t.TempDir(), &testWriter{t})

	err := render(t.Context(), designreview.SheetSettings{}, []designreview.Layout{{Out: "sheet.png"}})

	if err == nil {
		t.Fatal("no error")
	}
}

type testWriter struct{ t *testing.T }

func (w *testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p))
	return len(p), nil
}
