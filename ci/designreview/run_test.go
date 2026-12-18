package designreview_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Altirix/switchboard/ci/designreview"
	"github.com/Altirix/switchboard/internal/gittest"
)

const reviewScreens = `{"screens": [
  {"id": "overview", "route": "/", "boards": {"desktop": "Overview", "dark": "Overview, dark"}},
  {"id": "hosts", "route": "/hosts", "boards": {"desktop": "Hosts"}}
]}`

// shooter is a fake Playwright. It paints each screen of screens in each theme, in the colour that the checkout's
// colour file names, and keeps the checkouts it ran in.
type shooter struct {
	screens []string
	fail    error
	mu      sync.Mutex
	ran     []string
}

func (s *shooter) shoot(_ context.Context, checkout, shots string, themes, _ []string) error {
	s.mu.Lock()
	s.ran = append(s.ran, checkout)
	s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	name, err := os.ReadFile(filepath.Join(checkout, "colour")) //nolint:gosec // the test's repository
	if err != nil {
		return err
	}
	bg := paper
	if strings.TrimSpace(string(name)) == "grass" {
		bg = grass
	}
	for _, id := range s.screens {
		for _, theme := range themes {
			f, err := os.Create(filepath.Join(shots, id+"."+theme+".png")) //nolint:gosec // the test's folder
			if err != nil {
				return err
			}
			if err := encode(f, picture(60, 60, bg, image.Rect(0, 0, 12, 12))); err != nil {
				return err
			}
		}
	}
	return nil
}

// runs counts the runs in the checkout root and in other checkouts.
func (s *shooter) runs(root string) (inRoot, elsewhere int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.ran {
		if c == root {
			inRoot++
		} else {
			elsewhere++
		}
	}
	return inRoot, elsewhere
}

// repository is a git repository with the design map, a board picture, and the colour "paper" committed on main.
func repository(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(root, "design", "boards"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "design", "screens.json"), []byte(reviewScreens), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "colour"), []byte("paper\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writePNG(t, filepath.Join(root, "design", "boards", "overview.png"), picture(60, 60, color.RGBA{0, 0, 0xff, 0xff}))
	gittest.Run(t, root, "init", "--quiet", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "--quiet", "-m", "first")
	return root
}

func reviewConfig() designreview.Config {
	c := sheetConfig()
	c.Base, c.OutDir, c.CacheDir, c.Themes = "main", "out", "cache", []string{"light", "dark"}
	return c
}

func options(root string, s *shooter, log *bytes.Buffer) designreview.Options {
	return designreview.Options{
		Root: root, Base: "main", Themes: []string{"light", "dark"}, Out: filepath.Join(root, "out"),
		Before: true, After: true, Shoot: s.shoot, Render: writeLayouts, Log: log,
	}
}

func TestReviewWritesASheetForEachScreen(t *testing.T) {
	t.Parallel()
	root := repository(t)
	s := &shooter{screens: []string{"overview", "hosts"}}
	var log bytes.Buffer

	written, err := designreview.Review(t.Context(), options(root, s, &log), reviewConfig())

	want := []string{filepath.Join(root, "out", "overview.png"), filepath.Join(root, "out", "hosts.png")}
	if err != nil || !slices.Equal(written, want) {
		t.Fatalf("written %v, err %v, log:\n%s", written, err, log.String())
	}
	if !strings.Contains(log.String(), "(changed areas: 0 / 0)") {
		t.Errorf("the log has no area counts:\n%s", log.String())
	}
}

func TestReviewOutlinesWhatChangedSinceTheBase(t *testing.T) {
	t.Parallel()
	root := repository(t)
	if err := os.WriteFile(filepath.Join(root, "colour"), []byte("grass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &shooter{screens: []string{"overview"}}
	var log bytes.Buffer
	o := options(root, s, &log)
	o.Themes = []string{"light"}

	_, err := designreview.Review(t.Context(), o, reviewConfig())

	if err != nil || !strings.Contains(log.String(), "(changed areas: 1)") {
		t.Fatalf("err %v, log:\n%s", err, log.String())
	}
}

func TestReviewKeepsTheBeforePicturesOfABaseCommit(t *testing.T) {
	t.Parallel()
	root := repository(t)
	s := &shooter{screens: []string{"overview"}}
	var log bytes.Buffer
	if _, err := designreview.Review(t.Context(), options(root, s, &log), reviewConfig()); err != nil {
		t.Fatal(err)
	}

	_, err := designreview.Review(t.Context(), options(root, s, &log), reviewConfig())

	inRoot, elsewhere := s.runs(root)
	if err != nil || inRoot != 2 || elsewhere != 1 {
		t.Fatalf("err %v; runs here %d, in the base worktree %d; log:\n%s", err, inRoot, elsewhere, log.String())
	}
	if worktrees := gittest.Run(t, root, "worktree", "list"); strings.Count(worktrees, "\n") != 0 {
		t.Errorf("a worktree is left:\n%s", worktrees)
	}
}

func TestReviewReusesTheLastAfterPictures(t *testing.T) {
	t.Parallel()
	root := repository(t)
	s := &shooter{screens: []string{"overview"}}
	var log bytes.Buffer
	if _, err := designreview.Review(t.Context(), options(root, s, &log), reviewConfig()); err != nil {
		t.Fatal(err)
	}
	o := options(root, s, &log)
	o.After = false

	_, err := designreview.Review(t.Context(), o, reviewConfig())

	if inRoot, _ := s.runs(root); err != nil || inRoot != 1 {
		t.Fatalf("err %v; runs here %d, want 1", err, inRoot)
	}
}

func TestReviewWithNoBeforeTakesNoBasePictures(t *testing.T) {
	t.Parallel()
	root := repository(t)
	s := &shooter{screens: []string{"overview"}}
	var log bytes.Buffer
	o := options(root, s, &log)
	o.Before = false
	o.Notes = designreview.Notes{"overview": {Changed: "The title moved", Light: map[string][]designreview.Box{"Board": {{0, 0, 10, 10}}}}}

	written, err := designreview.Review(t.Context(), o, reviewConfig())

	if _, elsewhere := s.runs(root); err != nil || elsewhere != 0 || len(written) != 1 {
		t.Fatalf("err %v; base runs %d; written %v", err, elsewhere, written)
	}
}

func TestReviewTakesOnlyTheScreensAskedFor(t *testing.T) {
	t.Parallel()
	root := repository(t)
	s := &shooter{screens: []string{"overview", "hosts"}}
	var log bytes.Buffer
	o := options(root, s, &log)
	o.Before, o.Screens = false, []string{"hosts"}

	written, err := designreview.Review(t.Context(), o, reviewConfig())

	if err != nil || !slices.Equal(written, []string{filepath.Join(root, "out", "hosts.png")}) {
		t.Fatalf("written %v, err %v", written, err)
	}
}

func TestReviewLeavesOutScreensWithNoPicture(t *testing.T) {
	t.Parallel()
	root := repository(t)
	s := &shooter{screens: []string{"hosts"}}
	var log bytes.Buffer

	written, err := designreview.Review(t.Context(), options(root, s, &log), reviewConfig())

	if err != nil || !slices.Equal(written, []string{filepath.Join(root, "out", "hosts.png")}) {
		t.Fatalf("written %v, err %v", written, err)
	}
}

func TestReviewWarnsWhenNoPictureIsTaken(t *testing.T) {
	t.Parallel()
	root := repository(t)
	s := &shooter{fail: errors.New("playwright failed")}
	var log bytes.Buffer

	written, err := designreview.Review(t.Context(), options(root, s, &log), reviewConfig())

	if err != nil || len(written) != 0 {
		t.Fatalf("written %v, err %v", written, err)
	}
	for _, warning := range []string{"playwright failed", "no pictures from"} {
		if !strings.Contains(log.String(), warning) {
			t.Errorf("the log has no %q:\n%s", warning, log.String())
		}
	}
}

func TestReviewRefusesWhatItCannotDo(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(o *designreview.Options){
		"unknown screen":   func(o *designreview.Options) { o.Screens = []string{"overview", "nowhere"} },
		"unknown base":     func(o *designreview.Options) { o.Base = "no-such-branch" },
		"no design map":    func(o *designreview.Options) { o.Root = filepath.Dir(o.Root) },
		"out under a file": func(o *designreview.Options) { o.Out = filepath.Join(o.Root, "colour", "out") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := repository(t)
			var log bytes.Buffer
			o := options(root, &shooter{screens: []string{"overview"}}, &log)
			change(&o)

			_, err := designreview.Review(t.Context(), o, reviewConfig())

			if err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func encode(f *os.File, img image.Image) error {
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
