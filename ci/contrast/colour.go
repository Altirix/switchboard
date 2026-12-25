package contrast

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"strconv"
)

// colour is an sRGB colour, each part from 0 to 1.
type colour struct{ r, g, b, a float64 }

// theme is the value of each token, by its name without the "--".
type theme map[string]string

var (
	hexColour = regexp.MustCompile(`^#([0-9a-fA-F]{2})([0-9a-fA-F]{2})([0-9a-fA-F]{2})$`)
	tokenRef  = regexp.MustCompile(`^var\(--([\w-]+)\)$`)
	// tint is a token with some transparency: the only color-mix that a ground of the portal needs.
	tint = regexp.MustCompile(`^color-mix\(in srgb, (var\(--[\w-]+\)) (\d+)%, transparent\)$`)
)

// colour reads a hex colour, a token or a tint of a token.
func (t theme) colour(value string) (colour, error) {
	if m := tint.FindStringSubmatch(value); m != nil {
		c, err := t.colour(m[1])
		if err != nil {
			return c, err
		}
		percent, err := strconv.ParseFloat(m[2], 64)
		c.a = percent / 100
		return c, err
	}
	if m := tokenRef.FindStringSubmatch(value); m != nil {
		v, ok := t[m[1]]
		if !ok || tokenRef.MatchString(v) {
			return colour{}, fmt.Errorf("--%s has no colour", m[1])
		}
		return t.colour(v)
	}
	m := hexColour.FindStringSubmatch(value)
	if m == nil {
		return colour{}, fmt.Errorf("cannot read the colour %q", value)
	}
	var parts [3]float64
	for i := range parts {
		n, err := strconv.ParseUint(m[i+1], 16, 8)
		if err != nil {
			return colour{}, fmt.Errorf("cannot read the colour %q: %w", value, err)
		}
		parts[i] = float64(n) / 255
	}
	return colour{r: parts[0], g: parts[1], b: parts[2], a: 1}, nil
}

// with returns the theme with some tokens changed. A new value that names a token gets the value of t.
func (t theme) with(changes theme) theme {
	out := maps.Clone(t)
	for name, value := range changes {
		if m := tokenRef.FindStringSubmatch(value); m != nil {
			value = t[m[1]]
		}
		out[name] = value
	}
	return out
}

// over is what the eye sees of c in front of the opaque colour back.
func (c colour) over(back colour) colour {
	mix := func(front, behind float64) float64 { return front*c.a + behind*(1-c.a) }
	return colour{r: mix(c.r, back.r), g: mix(c.g, back.g), b: mix(c.b, back.b), a: 1}
}

// luminance is the relative luminance of WCAG 2.2.
func (c colour) luminance() float64 {
	linear := func(v float64) float64 {
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*linear(c.r) + 0.7152*linear(c.g) + 0.0722*linear(c.b)
}

// ratio is the contrast ratio of WCAG 2.2, from 1 to 21.
func ratio(a, b colour) float64 {
	la, lb := a.luminance(), b.luminance()
	return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
}
