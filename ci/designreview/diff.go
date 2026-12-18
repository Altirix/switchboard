package designreview

import (
	"image"
)

// Changed gives the areas where a and b differ, in their pixels, from the top left. A pixel that only one of them has
// differs. The areas are cells of d.Cell pixels, joined when they touch or are d.Merge pixels apart or closer.
func Changed(a, b image.Image, d DiffSettings) []image.Rectangle {
	g := changedCells(a, b, d)
	seen := make([]bool, len(g.hit))
	var groups []cellBox
	for i, hit := range g.hit {
		if hit && !seen[i] {
			groups = append(groups, g.flood(seen, i))
		}
	}
	near := (d.Merge + d.Cell - 1) / d.Cell
	var areas []image.Rectangle
	for _, box := range mergeBoxes(groups, near) {
		if box.n >= d.MinCells {
			areas = append(areas, image.Rect(box.x0*d.Cell, box.y0*d.Cell, (box.x1+1)*d.Cell, (box.y1+1)*d.Cell))
		}
	}
	return areas
}

// grid marks each cell of d.Cell pixels where a pixel differs.
type grid struct {
	hit  []bool
	w, h int
}

// cellBox is a box of cells, from x0, y0 to x1, y1 with both ends in, and the count of changed cells in it.
type cellBox struct{ x0, y0, x1, y1, n int }

func changedCells(a, b image.Image, d DiffSettings) grid {
	ra, rb := a.Bounds(), b.Bounds()
	w, h := max(ra.Dx(), rb.Dx()), max(ra.Dy(), rb.Dy())
	g := grid{w: (w + d.Cell - 1) / d.Cell, h: (h + d.Cell - 1) / d.Cell}
	g.hit = make([]bool, g.w*g.h)
	for y := range h {
		for x := range w {
			i := (y/d.Cell)*g.w + x/d.Cell
			if !g.hit[i] && pixelDiffers(a, b, x, y, d.Threshold) {
				g.hit[i] = true
			}
		}
	}
	return g
}

func pixelDiffers(a, b image.Image, x, y, threshold int) bool {
	pa, pb := image.Pt(x, y).Add(a.Bounds().Min), image.Pt(x, y).Add(b.Bounds().Min)
	if !pa.In(a.Bounds()) || !pb.In(b.Bounds()) {
		return true
	}
	r1, g1, b1, _ := a.At(pa.X, pa.Y).RGBA()
	r2, g2, b2, _ := b.At(pb.X, pb.Y).RGBA()
	for _, c := range [][2]uint32{{r1, r2}, {g1, g2}, {b1, b2}} {
		if abs(int(c[0]>>8)-int(c[1]>>8)) > threshold {
			return true
		}
	}
	return false
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// flood gives the box of the changed cells that touch start, also at a corner, and marks them seen.
func (g grid) flood(seen []bool, start int) cellBox {
	box := cellBox{x0: g.w, y0: g.h, x1: -1, y1: -1}
	stack := []int{start}
	seen[start] = true
	for len(stack) > 0 {
		i := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		x, y := i%g.w, i/g.w
		box = cellBox{min(box.x0, x), min(box.y0, y), max(box.x1, x), max(box.y1, y), box.n + 1}
		for dy := -1; dy <= 1; dy++ {
			for dx := -1; dx <= 1; dx++ {
				nx, ny := x+dx, y+dy
				if nx < 0 || ny < 0 || nx >= g.w || ny >= g.h {
					continue
				}
				if n := ny*g.w + nx; g.hit[n] && !seen[n] {
					seen[n] = true
					stack = append(stack, n)
				}
			}
		}
	}
	return box
}

// mergeBoxes joins boxes that are near cells apart or closer, until no two are.
func mergeBoxes(boxes []cellBox, near int) []cellBox {
	for merged := true; merged; {
		merged = false
		var out []cellBox
		for _, b := range boxes {
			i := -1
			for j, o := range out {
				if b.x0 <= o.x1+near+1 && o.x0 <= b.x1+near+1 && b.y0 <= o.y1+near+1 && o.y0 <= b.y1+near+1 {
					i = j
					break
				}
			}
			if i < 0 {
				out = append(out, b)
				continue
			}
			o := out[i]
			out[i] = cellBox{min(o.x0, b.x0), min(o.y0, b.y0), max(o.x1, b.x1), max(o.y1, b.y1), o.n + b.n}
			merged = true
		}
		boxes = out
	}
	return boxes
}
