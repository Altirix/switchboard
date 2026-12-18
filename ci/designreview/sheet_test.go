package designreview_test

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/ci/designreview"
)

// sheetConfig draws panels 60 pixels wide at scale 1.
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

// readLayout reads a sheet that writeLayouts wrote.
func readLayout(t *testing.T, path string) designreview.Layout {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test made the folder
	if err != nil {
		t.Fatal(err)
	}
	var l designreview.Layout
	if err := json.Unmarshal(data, &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestComposeOutlinesTheChangedAreaOnBothPictures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	before := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	after := writePNG(t, filepath.Join(dir, "b.png"), picture(60, 60, grass, image.Rect(24, 24, 36, 36)))
	sheet := designreview.Sheet{Title: "Before and after", Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{
		Title: "Light",
		Panels: []designreview.Panel{
			{Label: "Before", Image: before, DiffWith: "After"},
			{Label: "After", Image: after, DiffWith: "Before"},
		},
	}}}

	layout, counts, err := designreview.Compose(sheet, sheetConfig().Diff)

	area := []designreview.Outline{{N: 1, X: 24, Y: 24, W: 12, H: 12}}
	want := designreview.Layout{Title: "Before and after", Out: sheet.Out, Rows: []designreview.LayoutRow{{
		Title:   "Light",
		Changed: "Changed: 1 area outlined (no notes given)",
		Panels: []designreview.LayoutPanel{
			{Label: "Before", Image: before, Outlines: area},
			{Label: "After", Image: after, Outlines: area},
		},
	}}}
	if err != nil || !reflect.DeepEqual(counts, [][]int{{1, 1}}) || !reflect.DeepEqual(layout, want) {
		t.Fatalf("counts %v, err %v, layout %+v", counts, err, layout)
	}
}

func TestComposeOutlinesNothingOnEqualPictures(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	same := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	sheet := designreview.Sheet{Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{Panels: []designreview.Panel{
		{Label: "Before", Image: same, DiffWith: "After"},
		{Label: "After", Image: same, DiffWith: "Before"},
	}}}}

	layout, counts, err := designreview.Compose(sheet, sheetConfig().Diff)

	row := layout.Rows[0]
	if err != nil || !reflect.DeepEqual(counts, [][]int{{0, 0}}) || row.Changed != "Changed: nothing visible" {
		t.Fatalf("counts %v, err %v, changed %q", counts, err, row.Changed)
	}
	if len(row.Panels[0].Outlines)+len(row.Panels[1].Outlines) != 0 {
		t.Fatalf("outlines %+v", row.Panels)
	}
}

func TestComposeNumbersTheBoxesByHandFirst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	before := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	after := writePNG(t, filepath.Join(dir, "b.png"), picture(60, 60, grass, image.Rect(0, 0, 12, 12)))
	sheet := designreview.Sheet{Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{
		Changed: "The title moved",
		Panels: []designreview.Panel{
			{Label: "Before", Image: before},
			{Label: "After", Image: after, DiffWith: "Before", Boxes: []designreview.Box{{40, 40, 10, 10}}},
		},
	}}}

	layout, counts, err := designreview.Compose(sheet, sheetConfig().Diff)

	want := []designreview.Outline{{N: 1, X: 40, Y: 40, W: 10, H: 10}, {N: 2, X: 0, Y: 0, W: 12, H: 12}}
	row := layout.Rows[0]
	if err != nil || !reflect.DeepEqual(counts, [][]int{{designreview.NoDiff, 1}}) || !reflect.DeepEqual(row.Panels[1].Outlines, want) {
		t.Fatalf("counts %v, err %v, outlines %+v", counts, err, row.Panels[1].Outlines)
	}
	if row.Changed != "Changed: The title moved" {
		t.Errorf("changed %q", row.Changed)
	}
}

func TestComposeShowsAPanelWithNoPicture(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pic := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	sheet := designreview.Sheet{Out: filepath.Join(dir, "sheet.png"), Rows: []designreview.Row{{Panels: []designreview.Panel{
		{Label: "Before", Missing: "No such screen on the base commit", DiffWith: "After"},
		{Label: "After", Image: pic, DiffWith: "Before"},
		{Label: "Board"},
	}}}}

	layout, counts, err := designreview.Compose(sheet, sheetConfig().Diff)

	want := []designreview.LayoutPanel{
		{Label: "Before", Missing: "No such screen on the base commit", Outlines: []designreview.Outline{}},
		{Label: "After", Image: pic, Outlines: []designreview.Outline{}},
		{Label: "Board", Missing: "No picture", Outlines: []designreview.Outline{}},
	}
	nd := designreview.NoDiff
	if err != nil || !reflect.DeepEqual(counts, [][]int{{nd, nd, nd}}) || !reflect.DeepEqual(layout.Rows[0].Panels, want) {
		t.Fatalf("counts %v, err %v, panels %+v", counts, err, layout.Rows[0].Panels)
	}
	if layout.Rows[0].Changed != "" {
		t.Errorf("changed %q, want none", layout.Rows[0].Changed)
	}
}

func TestComposeCountsEachRow(t *testing.T) {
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

	layout, counts, err := designreview.Compose(sheet, sheetConfig().Diff)

	want := [][]int{{0, designreview.NoDiff}, {2, designreview.NoDiff}}
	if err != nil || !reflect.DeepEqual(counts, want) {
		t.Fatalf("counts %v, err %v, want %v", counts, err, want)
	}
	if got := layout.Rows[1].Changed; got != "Changed: 2 areas outlined (no notes given)" {
		t.Errorf("changed %q", got)
	}
}

func TestWriteSheetsHasTheRendererDrawEachSheet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pic := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	sheet := func(out string) designreview.Sheet {
		return designreview.Sheet{Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", Image: pic}}}}}
	}
	one, two := filepath.Join(dir, "one", "sheet.png"), filepath.Join(dir, "two", "deep", "sheet.png")
	var look designreview.SheetSettings
	render := func(ctx context.Context, l designreview.SheetSettings, sheets []designreview.Layout) error {
		look = l
		return writeLayouts(ctx, l, sheets)
	}

	counts, err := designreview.WriteSheets(t.Context(), []designreview.Sheet{sheet(one), sheet(two)}, sheetConfig(), render)

	nd := designreview.NoDiff
	if err != nil || !reflect.DeepEqual(counts, [][][]int{{{nd}}, {{nd}}}) || look != sheetConfig().Sheet {
		t.Fatalf("counts %v, err %v, look %+v", counts, err, look)
	}
	for _, out := range []string{one, two} {
		if got := readLayout(t, out); got.Rows[0].Panels[0].Image != pic {
			t.Errorf("%s: %+v", out, got)
		}
	}
}

func TestWriteSheetsDrawsNothingWithNoSheet(t *testing.T) {
	t.Parallel()
	render := func(context.Context, designreview.SheetSettings, []designreview.Layout) error {
		t.Error("the renderer ran")
		return nil
	}

	counts, err := designreview.WriteSheets(t.Context(), nil, sheetConfig(), render)

	if err != nil || counts != nil {
		t.Fatalf("counts %v, err %v", counts, err)
	}
}

func TestWriteSheetsFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pic := writePNG(t, filepath.Join(dir, "a.png"), picture(60, 60, grass))
	sheet := func(out string) designreview.Sheet {
		return designreview.Sheet{Out: out, Rows: []designreview.Row{{Panels: []designreview.Panel{{Label: "A", Image: pic}}}}}
	}
	broken := func(context.Context, designreview.SheetSettings, []designreview.Layout) error {
		return errors.New("no browser")
	}
	for name, c := range map[string]struct {
		sheet  designreview.Sheet
		render designreview.Renderer
	}{
		"folder is a file": {sheet(filepath.Join(file, "sheet.png")), writeLayouts},
		"bad sheet":        {designreview.Sheet{Out: filepath.Join(dir, "sheet.png")}, writeLayouts},
		"renderer fails":   {sheet(filepath.Join(dir, "sheet.png")), broken},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := designreview.WriteSheets(t.Context(), []designreview.Sheet{c.sheet}, sheetConfig(), c.render)

			if err == nil {
				t.Fatal("no error")
			}
		})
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

			_, _, err := designreview.Compose(sheet, sheetConfig().Diff)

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
