// Command icongen 生成应用图标（1024x1024 PNG）。
//
// 纯标准库：4 倍超采样后缩放，得到干净的圆角与抗锯齿边缘。
// 视觉语言与应用一致：深蓝夜色渐变 + 终端提示符。
package main

import (
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
)

const ss = 4         // 超采样倍数
const outSize = 1024 // 输出边长
const size = outSize * ss

func main() {
	img := image.NewRGBA(image.Rect(0, 0, size, size))

	// macOS 图标规范：1024 画布中内容占 824，四周留透明边距。
	margin := size * 0.0977
	radius := size * 0.18
	inner := [4]float64{margin, margin, float64(size) - margin, float64(size) - margin}

	top := rgb(23, 32, 78)     // #17204e 夜蓝
	bottom := rgb(86, 52, 128) // #563480 樱紫

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			if !inRoundRect(px, py, inner, radius) {
				continue
			}
			t := (px + py) / (2 * float64(size))
			img.SetRGBA(x, y, mix(top, bottom, t))
		}
	}

	// 一点点星尘，别让纯渐变显得太塑料。
	for i, s := range [][3]float64{
		{0.30, 0.26, 3.2}, {0.72, 0.21, 2.4}, {0.63, 0.33, 1.8},
		{0.22, 0.55, 1.6}, {0.80, 0.62, 2.2}, {0.45, 0.18, 1.4},
	} {
		cx, cy := s[0]*float64(size), s[1]*float64(size)
		rad := s[2] * ss * 1.6
		alpha := 0.75 - 0.06*float64(i)
		stampCircle(img, cx, cy, rad, rgb(220, 232, 255), alpha)
	}

	// 终端窗口轮廓
	box := [4]float64{
		inner[0] + 0.155*float64(size),
		inner[1] + 0.20*float64(size),
		inner[2] - 0.155*float64(size),
		inner[3] - 0.20*float64(size),
	}
	strokeRoundRect(img, box, 0.055*float64(size), 0.026*float64(size), rgb(236, 242, 255), 0.95)

	// 提示符 >_ 用框内局部坐标（0~1）定位，避免和边框比例脱钩。
	bx := func(v float64) float64 { return box[0] + v*(box[2]-box[0]) }
	by := func(v float64) float64 { return box[1] + v*(box[3]-box[1]) }
	lineW := 0.085 * (box[3] - box[1])

	p1 := [2]float64{bx(0.20), by(0.28)}
	p2 := [2]float64{bx(0.41), by(0.50)}
	p3 := [2]float64{bx(0.20), by(0.72)}
	segment(img, p1, p2, lineW, rgb(126, 231, 135), 1)
	segment(img, p2, p3, lineW, rgb(126, 231, 135), 1)

	u1 := [2]float64{bx(0.53), by(0.72)}
	u2 := [2]float64{bx(0.80), by(0.72)}
	segment(img, u1, u2, lineW, rgb(236, 242, 255), 0.95)

	dst := downscale(img, ss)
	outPath := "icon.png"
	if len(os.Args) > 1 {
		outPath = os.Args[1]
	}
	f, err := os.Create(outPath)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := png.Encode(f, dst); err != nil {
		panic(err)
	}
}

func rgb(r, g, b uint8) color.RGBA { return color.RGBA{r, g, b, 255} }

func mix(a, b color.RGBA, t float64) color.RGBA {
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	return color.RGBA{
		uint8(float64(a.R) + (float64(b.R)-float64(a.R))*t),
		uint8(float64(a.G) + (float64(b.G)-float64(a.G))*t),
		uint8(float64(a.B) + (float64(b.B)-float64(a.B))*t),
		255,
	}
}

func inRoundRect(x, y float64, r [4]float64, radius float64) bool {
	if x < r[0] || x > r[2] || y < r[1] || y > r[3] {
		return false
	}
	corners := [][2]float64{
		{r[0] + radius, r[1] + radius},
		{r[2] - radius, r[1] + radius},
		{r[0] + radius, r[3] - radius},
		{r[2] - radius, r[3] - radius},
	}
	if x > r[0]+radius && x < r[2]-radius {
		return true
	}
	if y > r[1]+radius && y < r[3]-radius {
		return true
	}
	for _, c := range corners {
		dx, dy := x-c[0], y-c[1]
		if dx*dx+dy*dy <= radius*radius {
			return true
		}
	}
	return false
}

// stampCircle 画一个柔边圆点（用于星尘）。
func stampCircle(img *image.RGBA, cx, cy, rad float64, c color.RGBA, alpha float64) {
	x0, x1 := int(cx-rad-1), int(cx+rad+2)
	y0, y1 := int(cy-rad-1), int(cy+rad+2)
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if x < 0 || y < 0 || x >= size || y >= size {
				continue
			}
			dx, dy := float64(x)+0.5-cx, float64(y)+0.5-cy
			d := math.Sqrt(dx*dx + dy*dy)
			if d > rad {
				continue
			}
			fade := 1 - d/rad
			blend(img, x, y, c, alpha*fade*fade)
		}
	}
}

// segment 用距离场画一条圆头粗线。
func segment(img *image.RGBA, a, b [2]float64, width float64, c color.RGBA, alpha float64) {
	half := width / 2
	x0 := int(math.Min(a[0], b[0]) - width - 1)
	x1 := int(math.Max(a[0], b[0]) + width + 1)
	y0 := int(math.Min(a[1], b[1]) - width - 1)
	y1 := int(math.Max(a[1], b[1]) + width + 1)
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if x < 0 || y < 0 || x >= size || y >= size {
				continue
			}
			d := distToSegment(float64(x)+0.5, float64(y)+0.5, a, b)
			if d <= half {
				blend(img, x, y, c, alpha)
			} else if d <= half+1.2 {
				blend(img, x, y, c, alpha*(1-(d-half)/1.2))
			}
		}
	}
}

func strokeRoundRect(img *image.RGBA, r [4]float64, radius, w float64, c color.RGBA, alpha float64) {
	outer := r
	inner := [4]float64{r[0] + w, r[1] + w, r[2] - w, r[3] - w}
	x0, x1 := int(r[0]-2), int(r[2]+2)
	y0, y1 := int(r[1]-2), int(r[3]+2)
	innerRadius := math.Max(radius-w, 1)
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if x < 0 || y < 0 || x >= size || y >= size {
				continue
			}
			px, py := float64(x)+0.5, float64(y)+0.5
			if inRoundRect(px, py, outer, radius) && !inRoundRect(px, py, inner, innerRadius) {
				blend(img, x, y, c, alpha)
			}
		}
	}
}

func distToSegment(px, py float64, a, b [2]float64) float64 {
	dx, dy := b[0]-a[0], b[1]-a[1]
	l2 := dx*dx + dy*dy
	if l2 == 0 {
		return math.Hypot(px-a[0], py-a[1])
	}
	t := ((px-a[0])*dx + (py-a[1])*dy) / l2
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	return math.Hypot(px-(a[0]+t*dx), py-(a[1]+t*dy))
}

func blend(img *image.RGBA, x, y int, c color.RGBA, alpha float64) {
	if alpha <= 0 {
		return
	}
	if alpha > 1 {
		alpha = 1
	}
	old := img.RGBAAt(x, y)
	if old.A == 0 {
		// 圆角外保持全透明，别让描边把边角撑成黑色方块。
		return
	}
	img.SetRGBA(x, y, color.RGBA{
		uint8(float64(old.R)*(1-alpha) + float64(c.R)*alpha),
		uint8(float64(old.G)*(1-alpha) + float64(c.G)*alpha),
		uint8(float64(old.B)*(1-alpha) + float64(c.B)*alpha),
		255,
	})
}

// downscale 用 ss×ss 盒式滤波缩小，顺带完成抗锯齿。
func downscale(src *image.RGBA, factor int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, outSize, outSize))
	n := float64(factor * factor)
	for y := 0; y < outSize; y++ {
		for x := 0; x < outSize; x++ {
			var r, g, b, a float64
			for dy := 0; dy < factor; dy++ {
				for dx := 0; dx < factor; dx++ {
					c := src.RGBAAt(x*factor+dx, y*factor+dy)
					r += float64(c.R)
					g += float64(c.G)
					b += float64(c.B)
					a += float64(c.A)
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / n), uint8(g / n), uint8(b / n), uint8(a / n)})
		}
	}
	return dst
}
