package designreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// Box is an area of a picture by hand: x, y, width and height, in the picture's pixels.
type Box [4]int

// Panel is one picture of a row, with its label. A panel with no image shows Missing in its place. A panel with
// DiffWith is compared pixel by pixel with the panel of that label in the same row. Boxes add areas by hand, for
// pictures that a pixel comparison cannot match, such as a page and its board.
type Panel struct {
	Label    string `json:"label"`
	Image    string `json:"image,omitempty"`
	Missing  string `json:"missing,omitempty"`
	DiffWith string `json:"diffWith,omitempty"`
	Boxes    []Box  `json:"boxes,omitempty"`
}

// Row is a row of panels, with a title and the words of what changed.
type Row struct {
	Title   string  `json:"title,omitempty"`
	Changed string  `json:"changed,omitempty"`
	Panels  []Panel `json:"panels"`
}

// Sheet is a review sheet: rows of panels, written as a PNG to Out.
type Sheet struct {
	Title string `json:"title,omitempty"`
	Out   string `json:"out"`
	Rows  []Row  `json:"rows"`
}

// NoDiff is the area count of a panel that is compared with nothing.
const NoDiff = -1

// ReadSheets reads a sheet file: one sheet, or a list of them. Paths in it are relative to the file.
func ReadSheets(path string) ([]Sheet, error) {
	data, err := os.ReadFile(path) //nolint:gosec // a path the developer gives on the command line
	if err != nil {
		return nil, err
	}
	var sheets []Sheet
	if err := json.Unmarshal(data, &sheets); err != nil {
		var one Sheet
		if err := json.Unmarshal(data, &one); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		sheets = []Sheet{one}
	}
	dir := filepath.Dir(path)
	for i := range sheets {
		if err := sheets[i].check(); err != nil {
			return nil, fmt.Errorf("%s: sheet %d: %w", path, i+1, err)
		}
		sheets[i].Out = Path(dir, sheets[i].Out)
		for _, row := range sheets[i].Rows {
			for p := range row.Panels {
				if row.Panels[p].Image != "" {
					row.Panels[p].Image = Path(dir, row.Panels[p].Image)
				}
			}
		}
	}
	return sheets, nil
}

func (s Sheet) check() error {
	if s.Out == "" || len(s.Rows) == 0 {
		return errors.New("needs an out and a row")
	}
	for r, row := range s.Rows {
		labels := map[string]bool{}
		for _, p := range row.Panels {
			if p.Label == "" || labels[p.Label] {
				return fmt.Errorf("row %d: each panel needs a label of its own", r+1)
			}
			labels[p.Label] = true
		}
		for _, p := range row.Panels {
			if p.DiffWith != "" && (!labels[p.DiffWith] || p.DiffWith == p.Label) {
				return fmt.Errorf("row %d: panel %q: diffWith %q is no other panel of the row", r+1, p.Label, p.DiffWith)
			}
		}
	}
	return nil
}

// Layout is a sheet ready to draw: each row with its "Changed:" line, and each panel with its numbered outlines.
// The sheet page (ci/e2e/sheet.ts) draws it in Chromium.
type Layout struct {
	Title string      `json:"title,omitempty"`
	Out   string      `json:"out"`
	Rows  []LayoutRow `json:"rows"`
}

// LayoutRow is a row of a Layout.
type LayoutRow struct {
	Title   string        `json:"title,omitempty"`
	Changed string        `json:"changed,omitempty"`
	Panels  []LayoutPanel `json:"panels"`
}

// LayoutPanel is a panel of a Layout: its picture, or the words in its place, and its outlines.
type LayoutPanel struct {
	Label    string    `json:"label"`
	Image    string    `json:"image,omitempty"`
	Missing  string    `json:"missing,omitempty"`
	Outlines []Outline `json:"outlines"`
}

// Outline is an area to outline on a picture, in its pixels, with its number. The boxes by hand come first, then
// the areas that the comparison found.
type Outline struct {
	N int `json:"n"`
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// Compose lays out the sheet: it compares the panels that name another, and numbers the areas. It gives, for each
// row and panel, how many changed areas the comparison found, or NoDiff.
func Compose(s Sheet, d DiffSettings) (Layout, [][]int, error) {
	if err := s.check(); err != nil {
		return Layout{}, nil, err
	}
	out := Layout{Title: s.Title, Out: s.Out}
	counts := make([][]int, len(s.Rows))
	for r, row := range s.Rows {
		panels, n, err := layoutPanels(row, d)
		if err != nil {
			return Layout{}, nil, err
		}
		counts[r] = n
		out.Rows = append(out.Rows, LayoutRow{Title: row.Title, Changed: changedLine(row.Changed, n), Panels: panels})
	}
	return out, counts, nil
}

func layoutPanels(row Row, d DiffSettings) ([]LayoutPanel, []int, error) {
	pics := map[string]image.Image{}
	for _, p := range row.Panels {
		if p.Image == "" {
			continue
		}
		img, err := readPNG(p.Image)
		if err != nil {
			return nil, nil, err
		}
		pics[p.Label] = img
	}
	panels := make([]LayoutPanel, len(row.Panels))
	counts := make([]int, len(row.Panels))
	for i, p := range row.Panels {
		panels[i] = LayoutPanel{Label: p.Label, Missing: orNone(p.Missing), Outlines: []Outline{}}
		counts[i] = NoDiff
		pic, ok := pics[p.Label]
		if !ok {
			continue
		}
		panels[i].Image, panels[i].Missing = p.Image, ""
		var areas []image.Rectangle
		for _, b := range p.Boxes {
			areas = append(areas, image.Rect(b[0], b[1], b[0]+b[2], b[1]+b[3]))
		}
		if other, ok := pics[p.DiffWith]; ok {
			found := Changed(pic, other, d)
			counts[i] = len(found)
			areas = append(areas, found...)
		}
		for n, a := range areas {
			panels[i].Outlines = append(panels[i].Outlines, Outline{N: n + 1, X: a.Min.X, Y: a.Min.Y, W: a.Dx(), H: a.Dy()})
		}
	}
	return panels, counts, nil
}

func orNone(s string) string {
	if s == "" {
		return "No picture"
	}
	return s
}

func readPNG(path string) (image.Image, error) {
	f, err := os.Open(path) //nolint:gosec // a picture the developer or the review run names
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return img, nil
}

// changedLine is the "Changed:" line of a row: its words, or, with none, how many areas the comparison outlined.
func changedLine(words string, counts []int) string {
	if words != "" {
		return "Changed: " + words
	}
	most := slices.Max(append([]int{NoDiff}, counts...))
	switch most {
	case NoDiff:
		return ""
	case 0:
		return "Changed: nothing visible"
	case 1:
		return "Changed: 1 area outlined (no notes given)"
	}
	return "Changed: " + strconv.Itoa(most) + " areas outlined (no notes given)"
}

// Renderer draws laid-out sheets and writes each to its Out. The sheet page in Chromium is the renderer of make
// design-review.
type Renderer func(ctx context.Context, look SheetSettings, sheets []Layout) error

// WriteSheets lays out the sheets and has render draw them. It gives the area counts of each sheet, as Compose does.
func WriteSheets(ctx context.Context, sheets []Sheet, c Config, render Renderer) ([][][]int, error) {
	layouts := make([]Layout, len(sheets))
	counts := make([][][]int, len(sheets))
	for i, s := range sheets {
		var err error
		if layouts[i], counts[i], err = Compose(s, c.Diff); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(s.Out), 0o750); err != nil {
			return nil, err
		}
	}
	if len(layouts) == 0 {
		return nil, nil
	}
	return counts, render(ctx, c.Sheet, layouts)
}
