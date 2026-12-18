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
	sans = "internal/portal/static/fonts/inter.woff2"
	mono = "internal/portal/static/fonts/jetbrains-mono.woff2"
)

func TestFindFontsTakesThePortalFonts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	touch(t, root, sans, mono)

	fonts, err := designreview.FindFonts(root)

	want := designreview.Fonts{Sans: filepath.Join(root, sans), Mono: filepath.Join(root, mono)}
	if err != nil || fonts != want {
		t.Fatalf("fonts %+v, err %v", fonts, err)
	}
}

func TestFindFontsNeedsBothFonts(t *testing.T) {
	t.Parallel()
	for name, files := range map[string][]string{"no mono": {sans}, "no sans": {mono}, "none": nil} {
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
