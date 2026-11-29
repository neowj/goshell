// Command appicon 把一张白底黑线的线稿图标做成应用图标。
//
// 做法：保留原图的白色卡片与黑色线条，只补上 macOS 要求的圆角与四周留白。
// 线条用亮度当蒙版叠加，原图的抗锯齿边缘会自然保留，不必手工描路径。
package main

import (
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"math"
	"os"
)

const size = 1024
const margin = 0.0977   // macOS 图标内容区约 824/1024
const radius = 0.18     // 圆角半径（相对画布）
const glyphRatio = 0.94 // 前景宽度占内容区的比例

func main() {
	if len(os.Args) < 3 {
		os.Stderr.WriteString("用法: appicon <输入.png> <输出.png>\n")
		os.Exit(2)
	}
	src := load(os.Args[1])
	canvas := whiteCard()
	overlayGlyph(canvas, src)
	write(os.Args[2], canvas)
}

func load(path string) image.Image {
	f, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		panic(err)
	}
	return img
}

func write(path string, img *image.RGBA) {
	f, err := os.Create(path)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		panic(err)
	}
}

// whiteCard 画白色圆角卡片，黑色线条会直接压在上面。
func whiteCard() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	m := size * margin
	inner := [4]float64{m, m, size - m, size - m}
	r := size * radius
	white := color.RGBA{255, 255, 255, 255}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			px, py := float64(x)+0.5, float64(y)+0.5
			if inRoundRect(px, py, inner, r) {
				img.SetRGBA(x, y, white)
			}
		}
	}
	return img
}

// overlayGlyph 把线稿反相贴到背景中央。
func overlayGlyph(dst *image.RGBA, src image.Image) {
	sb := src.Bounds()
	sw, sh := float64(sb.Dx()), float64(sb.Dy())

	target := size * (1 - 2*margin) * glyphRatio
	scale := target / math.Max(sw, sh)
	dw, dh := sw*scale, sh*scale
	ox, oy := (size-dw)/2, (size-dh)/2

	for y := 0; y < size; y++ {
		fy := (float64(y) + 0.5 - oy) / scale
		if fy < 0 || fy >= sh {
			continue
		}
		for x := 0; x < size; x++ {
			fx := (float64(x) + 0.5 - ox) / scale
			if fx < 0 || fx >= sw {
				continue
			}
			// 黑色线条 → alpha 1，白色底 → alpha 0，线条本身就是黑墨。
			lum := luminance(sample(src, fx+float64(sb.Min.X), fy+float64(sb.Min.Y)))
			alpha := 1 - lum
			if alpha <= 0.002 {
				continue
			}
			old := dst.RGBAAt(x, y)
			if old.A == 0 {
				continue // 圆角外保持透明
			}
			dst.SetRGBA(x, y, color.RGBA{
				blend(old.R, 0, alpha),
				blend(old.G, 0, alpha),
				blend(old.B, 0, alpha),
				255,
			})
		}
	}
}

// sample 双线性插值，避免线稿缩放后发毛。
func sample(img image.Image, x, y float64) color.RGBA {
	x0, y0 := int(math.Floor(x)), int(math.Floor(y))
	dx, dy := x-float64(x0), y-float64(y0)
	c00 := toRGBA(img.At(x0, y0))
	c10 := toRGBA(img.At(x0+1, y0))
	c01 := toRGBA(img.At(x0, y0+1))
	c11 := toRGBA(img.At(x0+1, y0+1))

	lerp := func(a, b uint8, t float64) float64 {
		return float64(a) + (float64(b)-float64(a))*t
	}
	top := [3]float64{
		lerp(c00.R, c10.R, dx), lerp(c00.G, c10.G, dx), lerp(c00.B, c10.B, dx),
	}
	bot := [3]float64{
		lerp(c01.R, c11.R, dx), lerp(c01.G, c11.G, dx), lerp(c01.B, c11.B, dx),
	}
	return color.RGBA{
		uint8(top[0] + (bot[0]-top[0])*dy),
		uint8(top[1] + (bot[1]-top[1])*dy),
		uint8(top[2] + (bot[2]-top[2])*dy),
		255,
	}
}

func toRGBA(c color.Color) color.RGBA {
	r, g, b, a := c.RGBA()
	if a == 0 {
		return color.RGBA{255, 255, 255, 0}
	}
	return color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), 255}
}

func luminance(c color.RGBA) float64 {
	return (0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)) / 255
}

func blend(base, top uint8, a float64) uint8 {
	return uint8(float64(base)*(1-a) + float64(top)*a)
}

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
	if x > r[0]+radius && x < r[2]-radius {
		return true
	}
	if y > r[1]+radius && y < r[3]-radius {
		return true
	}
	for _, c := range [][2]float64{
		{r[0] + radius, r[1] + radius},
		{r[2] - radius, r[1] + radius},
		{r[0] + radius, r[3] - radius},
		{r[2] - radius, r[3] - radius},
	} {
		dx, dy := x-c[0], y-c[1]
		if dx*dx+dy*dy <= radius*radius {
			return true
		}
	}
	return false
}
