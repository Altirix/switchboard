package portal

// glyphIcons maps each mark of the pages that neither Inter nor JetBrains Mono has to its symbol in
// static/icons.svg (docs/portal.md, section 9). A page writes the mark, and the "mark" template draws it. A mark that
// the fonts have stays text.
var glyphIcons = map[string]string{
	"✔": "check",
	"✖": "cross",
	"⏸": "pause",
	"◐": "half",
	"☰": "menu",
}

// icon gives the symbol that draws a mark, or "" when the fonts have the mark.
func icon(mark string) string {
	return glyphIcons[mark]
}
