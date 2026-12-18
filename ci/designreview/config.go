// Package designreview makes the review sheets of make design-review (design/README.md): pictures side by side,
// with the areas where two pictures differ outlined and numbered on both. Playwright takes the pictures. This package
// compares them and draws the sheets.
package designreview

import (
	"errors"
	"fmt"
	"image/color"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/Altirix/switchboard/ci/cliutil"
)

// Config is design/review.config.json.
type Config struct {
	// Base is the commit of the Before pictures.
	Base   string   `json:"base"`
	Themes []string `json:"themes"`
	// BoardDirs are folders with board pictures besides design/boards.
	BoardDirs []string `json:"boardDirs"`
	OutDir    string   `json:"outDir"`
	// CacheDir keeps the Before pictures of each base commit, so a second run takes no new ones.
	CacheDir string        `json:"cacheDir"`
	Sheet    SheetSettings `json:"sheet"`
	Diff     DiffSettings  `json:"diff"`
}

// SheetSettings are the look of a sheet: the width of a panel, the scale of the whole sheet, and the colour of the
// outlines, as #rrggbb.
type SheetSettings struct {
	PanelWidth int     `json:"panelWidth"`
	Scale      float64 `json:"scale"`
	Highlight  string  `json:"highlight"`
}

// DiffSettings are the rules of the comparison. Pictures are compared in square cells of Cell pixels. A pixel differs
// when a colour channel differs by more than Threshold. Changed cells that are Merge pixels apart or closer make one
// area. An area of fewer than MinCells changed cells is noise, and is dropped.
type DiffSettings struct {
	Cell      int `json:"cell"`
	Threshold int `json:"threshold"`
	Merge     int `json:"merge"`
	MinCells  int `json:"minCells"`
}

// Themes are the themes that the pictures can be taken in.
var Themes = []string{"light", "dark"}

// LoadConfig reads the config at path and checks it.
func LoadConfig(path string) (Config, error) {
	var c Config
	if err := cliutil.ReadJSON(path, &c); err != nil {
		return c, err
	}
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c Config) check() error {
	var errs []error
	if c.Base == "" || c.OutDir == "" || c.CacheDir == "" {
		errs = append(errs, errors.New("needs a base, an outDir and a cacheDir"))
	}
	if err := CheckThemes(c.Themes); err != nil {
		errs = append(errs, err)
	}
	if c.Sheet.PanelWidth < 1 || c.Sheet.Scale <= 0 {
		errs = append(errs, errors.New("sheet: panelWidth and scale must be above 0"))
	}
	if _, err := parseColour(c.Sheet.Highlight); err != nil {
		errs = append(errs, fmt.Errorf("sheet: highlight: %w", err))
	}
	if c.Diff.Cell < 1 || c.Diff.Threshold < 0 || c.Diff.Merge < 0 || c.Diff.MinCells < 1 {
		errs = append(errs, errors.New("diff: cell and minCells must be above 0, threshold and merge not below 0"))
	}
	return errors.Join(errs...)
}

// CheckThemes fails on an empty list or a theme that is not in Themes.
func CheckThemes(themes []string) error {
	if len(themes) == 0 {
		return errors.New("needs a theme")
	}
	for _, t := range themes {
		if !slices.Contains(Themes, t) {
			return fmt.Errorf("theme %q: the themes are light and dark", t)
		}
	}
	return nil
}

// Path is a path of the config: relative to root, unless it is absolute.
func Path(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

func parseColour(s string) (color.RGBA, error) {
	if len(s) != 7 || s[0] != '#' {
		return color.RGBA{}, fmt.Errorf("%q is not #rrggbb", s)
	}
	v, err := strconv.ParseUint(s[1:], 16, 32)
	if err != nil {
		return color.RGBA{}, fmt.Errorf("%q is not #rrggbb", s)
	}
	return color.RGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xff}, nil //nolint:gosec // 8 bits each
}
