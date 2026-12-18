package designreview

import (
	"image"
	"image/color"
	"image/draw"
)

// fill paints r with c, over what is there when c is not opaque.
func fill(dst *image.RGBA, r image.Rectangle, c color.RGBA) {
	draw.Draw(dst, r, image.NewUniform(c), image.Point{}, draw.Over)
}

// stroke draws the edge of r, width pixels wide, inside r.
func stroke(dst *image.RGBA, r image.Rectangle, width int, c color.RGBA) {
	fill(dst, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+width), c)
	fill(dst, image.Rect(r.Min.X, r.Max.Y-width, r.Max.X, r.Max.Y), c)
	fill(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+width, r.Max.Y), c)
	fill(dst, image.Rect(r.Max.X-width, r.Min.Y, r.Max.X, r.Max.Y), c)
}

// dashed draws the edge of r in dashes of dash pixels.
func dashed(dst *image.RGBA, r image.Rectangle, width, dash int, c color.RGBA) {
	for x := r.Min.X; x < r.Max.X; x += 2 * dash {
		end := min(x+dash, r.Max.X)
		fill(dst, image.Rect(x, r.Min.Y, end, r.Min.Y+width), c)
		fill(dst, image.Rect(x, r.Max.Y-width, end, r.Max.Y), c)
	}
	for y := r.Min.Y; y < r.Max.Y; y += 2 * dash {
		end := min(y+dash, r.Max.Y)
		fill(dst, image.Rect(r.Min.X, y, r.Min.X+width, end), c)
		fill(dst, image.Rect(r.Max.X-width, y, r.Max.X, end), c)
	}
}

// resize gives src at width w, with its height in proportion. Each new pixel is the mean of the pixels it covers, or
// the nearest pixel when the picture grows.
func resize(src image.Image, w int) *image.RGBA {
	b := src.Bounds()
	h := max(1, (b.Dy()*w+b.Dx()/2)/b.Dx())
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0, y1 := b.Min.Y+y*b.Dy()/h, b.Min.Y+max((y+1)*b.Dy()/h, y*b.Dy()/h+1)
		for x := range w {
			x0, x1 := b.Min.X+x*b.Dx()/w, b.Min.X+max((x+1)*b.Dx()/w, x*b.Dx()/w+1)
			dst.SetRGBA(x, y, mean(src, image.Rect(x0, y0, x1, y1)))
		}
	}
	return dst
}

func mean(src image.Image, r image.Rectangle) color.RGBA {
	var sr, sg, sb, sa, n uint64
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			c := color.RGBAModel.Convert(src.At(x, y)).(color.RGBA) //nolint:forcetypeassert // the RGBA model gives RGBA
			sr, sg, sb, sa, n = sr+uint64(c.R), sg+uint64(c.G), sb+uint64(c.B), sa+uint64(c.A), n+1
		}
	}
	//nolint:gosec // a mean of 8-bit values fits in 8 bits
	return color.RGBA{R: uint8(sr / n), G: uint8(sg / n), B: uint8(sb / n), A: uint8(sa / n)}
}
