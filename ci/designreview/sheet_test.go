package designreview_test

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/ci/designreview"
)

var highlight = color.RGBA{0xff, 0x2d, 0x7a, 0xff}

// sheetConfig draws panels 60 pixels wide at scale 1: the test pictures are 60 wide, so they are drawn as they are.
func sheetConfig() designreview.Config {
	return designreview.Config{
		Sheet: designreview.SheetSettings{PanelWidth: 60, Scale: 1, Highlight: "#ff2d7a"},
		Diff:  designreview.DiffSettings{Cell: 6, Threshold: 40, Merge: 18, MinCells: 2},
	}
}

func writePNG(t *testing.T, path string, img image.Image) string {
	t.Helper()
	f, err := os.Create(path) //nolint:gosec // the test made the folder
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func readSheet(t *testing.T, path string) *image.RGBA {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // the test made the folder
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	rgba, ok := img.(*image.RGBA)
	if !ok {
		rgba = image.NewRGBA(img.Bounds())
		for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
			for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
				rgba.Set(x, y, img.At(x, y))
			}
		}
	}
	return rgba
}

// pictureSpans finds the panels of a sheet by the colour of their pictures: the box of each run of columns that
// have pixels of c.
func pictureSpans(img *image.RGBA, c color.RGBA) []image.Rectangle {
	b := img.Bounds()
	var spans []image.Rectangle
	open := false
	for x := b.Min.X; x < b.Max.X; x++ {
		col := image.Rectangle{}
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if img.RGBAAt(x, y) == c {
				col = col.Union(image.Rect(x, y, x+1, y+1))
			}
		}
		switch {
		case !col.Empty() && open:
			spans[len(spans)-1] = spans[len(spans)-1].Union(col)
		case !col.Empty():
			spans = append(spans, col)
		}
		open = !col.Empty()
	}
	return spans
}

func hasColour(img *image.RGBA, r image.Rectangle, c color.RGBA) bool {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if img.RGBAAt(x, y) == c {
				return true
			}
		}
	}
	return false
}

func TestWriteSheetOutlinesTheChangedAreaOnBothPictures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sheet := designreview.Sheet{Title: "Before and after", Out: filepath.Join(dir, "out", "sheet.png"), Rows: []designreview.Row{{
		Title: "Light",
		Panels: []designreview.Panel{
			{Label: "Before", Image: writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass)), DiffWith: "After"},
			{Label: "After", Image: writePNG(t, filepath.Join(dir, "b.png"), picture(60, 60, grass, image.Rect(24, 24, 36, 36))), DiffWith: "Before"},
		},
	}}}

	counts, err := designreview.WriteSheet(sheet, sheetConfig())

	if err != nil || !reflect.DeepEqual(counts, [][]int{{1, 1}}) {
		t.Fatalf("counts %v, err %v", counts, err)
	}
	img := readSheet(t, sheet.Out)
	spans := pictureSpans(img, grass)
	if len(spans) != 2 {
		t.Fatalf("found %d pictures, want 2", len(spans))
	}
	for i, s := range spans {
		if !hasColour(img, s, highlight) {
			t.Errorf("picture %d has no outline", i+1)
		}
	}
}

func TestWriteSheetDrawsNoOutlineOnEqualPictures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	same := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	sheet := designreview.Sheet{Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{Panels: []designreview.Panel{
		{Label: "Before", Image: same, DiffWith: "After"},
		{Label: "After", Image: same, DiffWith: "Before"},
	}}}}

	counts, err := designreview.WriteSheet(sheet, sheetConfig())

	if err != nil || !reflect.DeepEqual(counts, [][]int{{0, 0}}) {
		t.Fatalf("counts %v, err %v", counts, err)
	}
	img := readSheet(t, sheet.Out)
	for i, s := range pictureSpans(img, grass) {
		if hasColour(img, s, highlight) {
			t.Errorf("picture %d has an outline", i+1)
		}
	}
}

func TestWriteSheetOutlinesBoxesByHand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sheet := designreview.Sheet{Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{
		Changed: "The title moved… ✓",
		Panels: []designreview.Panel{
			{Label: "Board", Image: writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass)), Boxes: []designreview.Box{{20, 20, 10, 10}}},
		},
	}}}

	counts, err := designreview.WriteSheet(sheet, sheetConfig())

	if err != nil || !reflect.DeepEqual(counts, [][]int{{designreview.NoDiff}}) {
		t.Fatalf("counts %v, err %v", counts, err)
	}
	img := readSheet(t, sheet.Out)
	if spans := pictureSpans(img, grass); len(spans) != 1 || !hasColour(img, spans[0], highlight) {
		t.Fatal("the box is not outlined on the picture")
	}
}

func TestWriteSheetShowsAPanelWithNoPicture(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sheet := designreview.Sheet{Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{Panels: []designreview.Panel{
		{Label: "Before", Missing: "No such screen on the base commit", DiffWith: "After"},
		{Label: "After", Image: writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass)), DiffWith: "Before"},
		{Label: "Board"},
	}}}}

	counts, err := designreview.WriteSheet(sheet, sheetConfig())

	if err != nil || !reflect.DeepEqual(counts, [][]int{{designreview.NoDiff, designreview.NoDiff, designreview.NoDiff}}) {
		t.Fatalf("counts %v, err %v", counts, err)
	}
	if spans := pictureSpans(readSheet(t, sheet.Out), grass); len(spans) != 1 {
		t.Fatalf("found %d pictures, want 1", len(spans))
	}
}

func TestWriteSheetCountsEachRow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	plain := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	twice := writePNG(t, filepath.Join(dir, "b.png"), picture(60, 60, grass, image.Rect(0, 0, 12, 12), image.Rect(48, 48, 60, 60)))
	row := func(before, after string) designreview.Row {
		return designreview.Row{Panels: []designreview.Panel{
			{Label: "Before", Image: before, DiffWith: "After"},
			{Label: "After", Image: after},
		}}
	}
	sheet := designreview.Sheet{Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{row(plain, plain), row(plain, twice)}}

	counts, err := designreview.WriteSheet(sheet, sheetConfig())

	want := [][]int{{0, designreview.NoDiff}, {2, designreview.NoDiff}}
	if err != nil || !reflect.DeepEqual(counts, want) {
		t.Fatalf("counts %v, err %v, want %v", counts, err, want)
	}
}

func TestComposeGrowsWithTheScale(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sheet := designreview.Sheet{Title: "Scale", Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{
		Title:  "Light",
		Panels: []designreview.Panel{{Label: "A", Image: writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))}},
	}}}
	single, double := sheetConfig(), sheetConfig()
	double.Sheet.Scale = 2

	one, _, err1 := designreview.Compose(sheet, single)
	two, _, err2 := designreview.Compose(sheet, double)

	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if two.Bounds().Dx() != 2*one.Bounds().Dx() || two.Bounds().Dy() != 2*one.Bounds().Dy() {
		t.Fatalf("scale 1 is %v, scale 2 is %v", one.Bounds(), two.Bounds())
	}
}

func TestComposeRefusesABadSheet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pic := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	text := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(text, []byte("not a picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "sheet.png")
	for name, sheet := range map[string]designreview.Sheet{
		"no row":              {Out: out},
		"no out":              {Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", Image: pic}}}}},
		"two panels, a label": {Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A"}, {Label: "A"}}}}},
		"no label":            {Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Image: pic}}}}},
		"diff with no panel":  {Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", DiffWith: "B"}}}}},
		"diff with itself":    {Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", DiffWith: "A"}}}}},
		"no such picture":     {Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", Image: filepath.Join(dir, "none.png")}}}}},
		"not a picture":       {Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", Image: text}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, err := designreview.Compose(sheet, sheetConfig())

			if err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestWriteSheetFailsWhenItCannotWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pic := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	for name, out := range map[string]string{"folder is a file": filepath.Join(file, "sheet.png"), "out is a folder": dir} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sheet := designreview.Sheet{Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", Image: pic}}}}}

			_, err := designreview.WriteSheet(sheet, sheetConfig())

			if err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestReadSheetsTakesPathsFromTheFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, data := range map[string]string{
		"one sheet":  `{"out": "ab.png", "rows": [{"panels": [{"label": "A", "image": "pics/a.png", "diffWith": "B"}, {"label": "B", "image": "/abs/b.png"}]}]}`,
		"sheet list": `[{"out": "ab.png", "rows": [{"panels": [{"label": "A", "image": "pics/a.png", "diffWith": "B"}, {"label": "B", "image": "/abs/b.png"}]}]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}

			sheets, err := designreview.ReadSheets(path)

			want := []designreview.Sheet{{Out: filepath.Join(dir, "ab.png"), Rows: []designreview.Row{{Panels: []designreview.Panel{
				{Label: "A", Image: filepath.Join(dir, "pics", "a.png"), DiffWith: "B"},
				{Label: "B", Image: "/abs/b.png"},
			}}}}}
			if err != nil || !reflect.DeepEqual(sheets, want) {
				t.Fatalf("sheets %+v, err %v", sheets, err)
			}
		})
	}
}

func TestReadSheetsRefusesABadFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, data := range map[string]string{
		"no file":           "",
		"not JSON":          `{`,
		"sheet with no row": `{"out": "a.png"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
			if data != "" {
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			_, err := designreview.ReadSheets(path)

			if err == nil {
				t.Fatal("no error")
			}
		})
	}
}
