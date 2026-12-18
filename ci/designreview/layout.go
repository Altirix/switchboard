package designreview

import (
	"image"
	"image/color"
	"strconv"
)

// tintAlpha is the cover of the fill of an outlined area.
const tintAlpha = 0x22

func premultiply(c uint8) uint8 { return uint8(uint16(c) * tintAlpha / 0xff) } //nolint:gosec // under 0xff

// pen lays out a sheet from the top down. With no canvas it only measures, so the sheet is laid out twice: once to
// know its height, then to draw.
type pen struct {
	dst   *image.RGBA
	l     look
	width int
	y     int
}

func drawSheet(s Sheet, rows [][]panelImage, l look) *image.RGBA {
	width := 0
	for _, panels := range rows {
		n := len(panels)
		width = max(width, n*l.panel+max(0, n-1)*l.unit*24)
	}
	width = max(width, textWidth(s.Title, 2*l.text), textWidth(legend, l.text)+l.unit*20) + 2*l.margin()
	measure := &pen{l: l, width: width}
	measure.sheet(s, rows)
	p := &pen{dst: image.NewRGBA(image.Rect(0, 0, width, measure.y)), l: l, width: width}
	fill(p.dst, p.dst.Bounds(), background)
	p.sheet(s, rows)
	return p.dst
}

const legend = "outlined areas differ from the panel they are compared with"

func (l look) margin() int { return 20 * l.unit }

func (p *pen) sheet(s Sheet, rows [][]panelImage) {
	u := p.l.unit
	p.y = 16 * u
	if s.Title != "" {
		p.text(p.l.margin(), s.Title, 2*p.l.text, true)
		p.y += 2*p.l.text*glyphH + 8*u
	}
	key := image.Rect(0, 0, 14*u, 10*u).Add(image.Pt(p.l.margin(), p.y+3*u))
	if p.dst != nil {
		stroke(p.dst, key, 2*u, p.l.highlight)
	}
	p.text(key.Max.X+6*u, legend, p.l.text, false)
	p.y += p.l.text*glyphH + 8*u
	for r, row := range s.Rows {
		p.row(row, rows[r])
	}
	p.y += 16 * u
}

func (p *pen) row(row Row, panels []panelImage) {
	u, ts := p.l.unit, p.l.text
	p.y += 14 * u
	if row.Title != "" {
		p.text(p.l.margin(), row.Title, ts, true)
		p.y += ts*glyphH + 6*u
	}
	for _, line := range wrap(changedLine(row, panels), p.width-2*p.l.margin(), ts) {
		p.text(p.l.margin(), line, ts, false)
		p.y += ts*glyphH + 4*u
	}
	p.y += 6 * u
	x, tallest := p.l.margin(), 0
	for _, panel := range panels {
		tallest = max(tallest, p.panel(x, panel))
		x += p.l.panel + 24*u
	}
	p.y += tallest
}

// panel draws a panel at x, from the pen's height, and gives its height.
func (p *pen) panel(x int, panel panelImage) int {
	u, ts := p.l.unit, p.l.text
	caption := image.Rect(0, 0, min(textWidth(panel.Label, ts)+20*u, p.l.panel), ts*glyphH+10*u).Add(image.Pt(x, p.y))
	top := caption.Max.Y + 6*u
	height := 160 * u
	if panel.pic != nil {
		height = panel.pic.Bounds().Dy()
	}
	if p.dst == nil {
		return top - p.y + height
	}
	fill(p.dst, caption, pill)
	drawText(p.dst, x+10*u, caption.Min.Y+5*u, panel.Label, ts, white)
	area := image.Rect(x, top, x+p.l.panel, top+height)
	if panel.pic == nil {
		dashed(p.dst, area, 2*u, 6*u, edge)
		for i, line := range wrap(orNone(panel.Missing), p.l.panel-20*u, ts) {
			drawText(p.dst, x+10*u, top+height/2-ts*glyphH+i*(ts*glyphH+4*u), line, ts, quiet)
		}
		return top - p.y + height
	}
	fill(p.dst, area.Inset(-u), edge)
	drawPic(p.dst, panel.pic, area.Min)
	for n, a := range panel.areas {
		p.outline(a.Add(area.Min), area.Min.Y, n+1)
	}
	return top - p.y + height
}

func orNone(s string) string {
	if s == "" {
		return "No picture"
	}
	return s
}

func drawPic(dst, pic *image.RGBA, at image.Point) {
	b := pic.Bounds()
	for y := range b.Dy() {
		copy(dst.Pix[dst.PixOffset(at.X, at.Y+y):], pic.Pix[pic.PixOffset(0, y):pic.PixOffset(b.Dx(), y)])
	}
}

// outline draws an area with its number: a light fill, an edge, and the number in a tag above the area, or inside it
// at the top of the picture.
func (p *pen) outline(a image.Rectangle, top, n int) {
	u, h := p.l.unit, p.l.highlight
	box := a.Inset(-3 * u)
	tint := color.RGBA{R: premultiply(h.R), G: premultiply(h.G), B: premultiply(h.B), A: tintAlpha}
	fill(p.dst, box, tint)
	stroke(p.dst, box, 3*u, h)
	label := strconv.Itoa(n)
	tag := image.Rect(0, 0, textWidth(label, p.l.text)+6*u, p.l.text*glyphH+4*u)
	at := box.Min.Sub(image.Pt(0, tag.Dy()))
	if at.Y < top {
		at = box.Min
	}
	fill(p.dst, tag.Add(at), h)
	drawText(p.dst, at.X+3*u, at.Y+2*u, label, p.l.text, white)
}

// text draws s at x, at the pen's height. Bold draws it twice, one unit apart.
func (p *pen) text(x int, s string, size int, bold bool) {
	if p.dst == nil {
		return
	}
	drawText(p.dst, x, p.y, s, size, ink)
	if bold {
		drawText(p.dst, x+p.l.unit, p.y, s, size, ink)
	}
}
