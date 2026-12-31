package main

import (
	"fmt"
	"math"
	"strconv"
)

// Colour maths shared with the shell panel's Model.js: hue is 0..360 and
// everything else 0..1, so a preset reads the same in both pickers.

type RGB struct{ R, G, B float64 }

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

func wrapHue(h float64) float64 {
	h = math.Mod(h, 360)
	if h < 0 {
		h += 360
	}
	return h
}

func hslToRGB(h, s, l float64) RGB {
	h = wrapHue(h)
	c := (1 - math.Abs(2*l-1)) * s
	hp := h / 60
	x := c * (1 - math.Abs(math.Mod(hp, 2)-1))
	var r, g, b float64
	switch {
	case hp < 1:
		r, g = c, x
	case hp < 2:
		r, g = x, c
	case hp < 3:
		g, b = c, x
	case hp < 4:
		g, b = x, c
	case hp < 5:
		r, b = x, c
	default:
		r, b = c, x
	}
	m := l - c/2
	return RGB{r + m, g + m, b + m}
}

func rgbToHSL(c RGB) (h, s, l float64) {
	max := math.Max(c.R, math.Max(c.G, c.B))
	min := math.Min(c.R, math.Min(c.G, c.B))
	l = (max + min) / 2
	d := max - min
	if d < 1e-6 {
		return 0, 0, l
	}
	s = d / (1 - math.Abs(2*l-1))
	switch max {
	case c.R:
		h = math.Mod((c.G-c.B)/d, 6)
	case c.G:
		h = (c.B-c.R)/d + 2
	default:
		h = (c.R-c.G)/d + 4
	}
	h *= 60
	if h < 0 {
		h += 360
	}
	return h, clamp(s, 0, 1), clamp(l, 0, 1)
}

func channel(v float64) int { return int(clamp(math.Round(v*255), 0, 255)) }

func hexOf(c RGB) string {
	return fmt.Sprintf("#%02x%02x%02x", channel(c.R), channel(c.G), channel(c.B))
}

func parseHex(s string) (RGB, bool) {
	if len(s) == 7 && s[0] == '#' {
		s = s[1:]
	}
	if len(s) != 6 {
		return RGB{}, false
	}
	n, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return RGB{}, false
	}
	return RGB{float64(n>>16&255) / 255, float64(n>>8&255) / 255, float64(n&255) / 255}, true
}

// rgbToXY is the conversion the OpenHue CLI uses for --rgb, so the bridge
// gets the same xy from either picker.
func rgbToXY(c RGB) (float64, float64) {
	gam := func(v float64) float64 {
		if v > 0.04045 {
			return math.Pow((v+0.055)/1.055, 2.4)
		}
		return v / 12.92
	}
	r, g, b := gam(c.R), gam(c.G), gam(c.B)
	X := r*0.4124 + g*0.3576 + b*0.1805
	Y := r*0.2126 + g*0.7152 + b*0.0722
	Z := r*0.0193 + g*0.1192 + b*0.9505
	sum := X + Y + Z
	if sum == 0 {
		return 0, 0
	}
	return X / sum, Y / sum
}

// xyToRGB turns the bridge's CIE xy into sRGB, as Model.js does, so the
// picker opens on the colour the room is already showing.
func xyToRGB(x, y, bri float64) RGB {
	if !(y > 0) {
		return RGB{1, 1, 1}
	}
	Y := clamp(bri, 0.01, 1)
	X := (Y / y) * x
	Z := (Y / y) * (1 - x - y)
	r := X*1.656492 - Y*0.354851 - Z*0.255038
	g := -X*0.707196 + Y*1.655397 + Z*0.036152
	b := X*0.051713 - Y*0.121364 + Z*1.011530
	gam := func(c float64) float64 {
		c = math.Max(0, c)
		if c <= 0.0031308 {
			return 12.92 * c
		}
		return 1.055*math.Pow(c, 1/2.4) - 0.055
	}
	r, g, b = gam(r), gam(g), gam(b)
	if max := math.Max(r, math.Max(g, b)); max > 1 {
		r, g, b = r/max, g/max, b/max
	}
	return RGB{clamp(r, 0, 1), clamp(g, 0, 1), clamp(b, 0, 1)}
}

func blend(a, b RGB, t float64) RGB {
	return RGB{a.R + (b.R-a.R)*t, a.G + (b.G-a.G)*t, a.B + (b.B-a.B)*t}
}

func inverse(c RGB) RGB { return RGB{1 - c.R, 1 - c.G, 1 - c.B} }

func luminance(c RGB) float64 { return 0.2126*c.R + 0.7152*c.G + 0.0722*c.B }
