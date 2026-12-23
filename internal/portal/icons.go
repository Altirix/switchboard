package portal

// glyphIcons maps each mark that the pages draw as an icon to its symbol in static/icons.svg (docs/portal.md, section 9).
// A page writes the mark, and the "mark" template draws it. Any other mark stays text.
var glyphIcons = map[string]string{
	"✔": "check",
	"✖": "cross",
	"⏸": "pause",
	"◐": "half",
	"☰": "menu",
	"⚠": "warn",
}

// icon gives the symbol that draws a mark, or "" when the mark stays text.
func icon(mark string) string {
	return glyphIcons[mark]
}
