package designreview

import (
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"regexp"
	"strings"
)

// The font of the sheets: font.txt, 5 by 8 pixels, drawn at a whole scale. Each glyph takes one more column as space.
const (
	glyphW   = 5
	glyphH   = 8
	glyphAdv = glyphW + 1
)

//go:embed font.txt
var fontText string

var (
	glyphs  = mustParseFont(fontText)
	glyphRe = regexp.MustCompile(`^[.#]{5}$`)
	// plain spells the characters out of the font that the sheets meet, such as those of the portal's labels.
	plain = strings.NewReplacer("…", "...", "·", ".", "→", "->", "←", "<-", "↗", "^", "–", "-", "—", "-", "✔", "v",
		"“", `"`, "”", `"`, "‘", "'", "’", "'")
)

type glyph [glyphH][glyphW]bool

func mustParseFont(text string) map[rune]glyph {
	font, err := parseFont(text)
	if err != nil {
		panic(err)
	}
	return font
}

func parseFont(text string) (map[rune]glyph, error) {
	font := map[rune]glyph{}
	for n, line := range strings.Split(strings.TrimSpace(text), "\n") {
		f := strings.Fields(line)
		if len(f) != glyphH+1 || !glyphRe.MatchString(f[1]) {
			if strings.HasPrefix(line, "#") {
				continue
			}
			return nil, fmt.Errorf("font line %d: want a character and %d rows", n+1, glyphH)
		}
		r := []rune(f[0])[0]
		if f[0] == "space" {
			r = ' '
		}
		var g glyph
		for y, row := range f[1:] {
			for x, c := range row {
				g[y][x] = c == '#'
			}
		}
		font[r] = g
	}
	return font, nil
}

// fontSafe spells s with the characters of the font. A character it has no glyph for is a "?".
func fontSafe(s string) []rune {
	runes := []rune(plain.Replace(s))
	for i, r := range runes {
		if _, ok := glyphs[r]; !ok {
			runes[i] = '?'
		}
	}
	return runes
}

// textWidth is the width of s at the given scale.
func textWidth(s string, size int) int {
	n := len(fontSafe(s))
	if n == 0 {
		return 0
	}
	return (n*glyphAdv - 1) * size
}

// drawText draws s with its top left at x, y.
func drawText(dst *image.RGBA, x, y int, s string, size int, c color.RGBA) {
	for i, r := range fontSafe(s) {
		g := glyphs[r]
		for gy := range glyphH {
			for gx := range glyphW {
				if g[gy][gx] {
					fill(dst, image.Rect(0, 0, size, size).Add(image.Pt(x+(i*glyphAdv+gx)*size, y+gy*size)), c)
				}
			}
		}
	}
}

// wrap breaks s into lines no wider than width, at spaces. A word wider than width gets a line of its own.
func wrap(s string, width, size int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(s) {
		next := strings.TrimSpace(line + " " + word)
		if line != "" && textWidth(next, size) > width {
			lines = append(lines, line)
			next = word
		}
		line = next
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}
