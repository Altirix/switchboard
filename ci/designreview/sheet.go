package designreview

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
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

// The colours of the sheet around the pictures.
var (
	background = color.RGBA{0xf1, 0xf0, 0xec, 0xff}
	ink        = color.RGBA{0x22, 0x22, 0x22, 0xff}
	quiet      = color.RGBA{0x77, 0x77, 0x77, 0xff}
	pill       = color.RGBA{0x26, 0x25, 0x2b, 0xff}
	white      = color.RGBA{0xff, 0xff, 0xff, 0xff}
	edge       = color.RGBA{0xd8, 0xd6, 0xd0, 0xff}
)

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

// WriteSheet draws the sheet and writes it to its Out. It gives, for each row and panel, how many changed areas the
// pixel comparison outlined, or NoDiff.
func WriteSheet(s Sheet, c Config) ([][]int, error) {
	img, counts, err := Compose(s, c)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(s.Out), 0o750); err != nil {
		return nil, err
	}
	f, err := os.Create(s.Out)
	if err != nil {
		return nil, err
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", s.Out, err)
	}
	return counts, f.Close()
}

// look is the sizes of a sheet at its scale.
type look struct {
	unit, text, panel int
	highlight         color.RGBA
}

func lookOf(c Config) look {
	unit := func(v float64) int { return max(1, int(math.Round(v*c.Sheet.Scale))) }
	h, _ := parseColour(c.Sheet.Highlight)
	return look{unit: unit(1), text: unit(2), panel: unit(float64(c.Sheet.PanelWidth)), highlight: h}
}

// panelImage is a panel ready to draw: its picture at the panel width, and its areas in those pixels.
type panelImage struct {
	Panel
	pic   *image.RGBA
	areas []image.Rectangle
	count int
}

// Compose draws the sheet. See WriteSheet.
func Compose(s Sheet, c Config) (*image.RGBA, [][]int, error) {
	if err := s.check(); err != nil {
		return nil, nil, err
	}
	l := lookOf(c)
	rows := make([][]panelImage, len(s.Rows))
	counts := make([][]int, len(s.Rows))
	for r, row := range s.Rows {
		var err error
		if rows[r], err = preparePanels(row, c.Diff, l); err != nil {
			return nil, nil, err
		}
		for _, p := range rows[r] {
			counts[r] = append(counts[r], p.count)
		}
	}
	return drawSheet(s, rows, l), counts, nil
}

func preparePanels(row Row, d DiffSettings, l look) ([]panelImage, error) {
	pics := map[string]image.Image{}
	for _, p := range row.Panels {
		if p.Image == "" {
			continue
		}
		img, err := readPNG(p.Image)
		if err != nil {
			return nil, err
		}
		pics[p.Label] = img
	}
	out := make([]panelImage, len(row.Panels))
	for i, p := range row.Panels {
		out[i] = panelImage{Panel: p, count: NoDiff}
		pic, ok := pics[p.Label]
		if !ok {
			continue
		}
		var areas []image.Rectangle
		for _, b := range p.Boxes {
			areas = append(areas, image.Rect(b[0], b[1], b[0]+b[2], b[1]+b[3]))
		}
		if other, ok := pics[p.DiffWith]; ok {
			found := Changed(pic, other, d)
			out[i].count = len(found)
			areas = append(areas, found...)
		}
		out[i].pic = resize(pic, l.panel)
		k := float64(l.panel) / float64(pic.Bounds().Dx())
		for _, a := range areas {
			out[i].areas = append(out[i].areas, image.Rect(scale(a.Min.X, k), scale(a.Min.Y, k), scale(a.Max.X, k), scale(a.Max.Y, k)))
		}
	}
	return out, nil
}

func scale(v int, k float64) int { return int(math.Round(float64(v) * k)) }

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
func changedLine(row Row, panels []panelImage) string {
	if row.Changed != "" {
		return "Changed: " + row.Changed
	}
	most := NoDiff
	for _, p := range panels {
		most = max(most, p.count)
	}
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
