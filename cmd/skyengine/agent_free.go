package main

import (
	"fmt"
	"math"
)

// shapePointsAt lets the model draw anywhere in the picture, any size.
func shapePointsAt(shape string, bx, by, bw, bh int) []string {
	if bw < 20 {
		bw = 20
	}
	if bh < 20 {
		bh = 20
	}
	cx, cy := bx+bw/2, by+bh/2
	r := bw / 2
	if bh/2 < r {
		r = bh / 2
	}
	if r < 10 {
		r = 10
	}
	var pts [][2]int
	switch shape {
	case "circle", "ring", "oval":
		for i := 0; i <= 32; i++ {
			a := float64(i) * 2 * math.Pi / 32
			pts = append(pts, [2]int{cx + int(float64(r)*math.Cos(a)), cy + int(float64(r)*math.Sin(a))})
		}
	case "heart":
		pts = [][2]int{{cx, cy - 60}, {cx - 55, cy - 95}, {cx - 100, cy - 70}, {cx - 100, cy - 20}, {cx, cy + 80}, {cx + 100, cy - 20}, {cx + 100, cy - 70}, {cx + 55, cy - 95}, {cx, cy - 60}}
	case "line":
		pts = [][2]int{{bx, by}, {bx + bw, by + bh}}
	case "triangle":
		pts = [][2]int{{cx, by}, {bx + bw, by + bh}, {bx, by + bh}, {cx, by}}
	default:
		pts = [][2]int{{bx, by}, {bx + bw, by}, {bx + bw, by + bh}, {bx, by + bh}, {bx, by}}
	}
	out := make([]string, 0, len(pts))
	for _, p := range pts {
		out = append(out, fmt.Sprintf("%d,%d", p[0], p[1]))
	}
	return out
}
