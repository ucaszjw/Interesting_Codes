package media

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
)

const (
	keyframeCell   = 128 // edge of one frame cell in the strip
	keyframeGap    = 4
	keyframeSample = 32 // downscaled edge used for frame differencing
	keyframeMaxPx  = 40_000_000
)

// StickerKeyframes picks a few representative frames of an animated GIF and lays
// them left to right on one JPEG strip. A vision model that is given only the
// first frame (what a normal GIF→JPEG thumbnail does) misses the punchline;
// the strip lets one call describe the whole motion. It reports animated=false
// for still images and non-GIF data, so callers can keep the plain path.
func StickerKeyframes(data []byte, max int) ([]byte, bool, error) {
	if len(data) == 0 {
		return nil, false, nil
	}
	g, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil || len(g.Image) < 2 {
		return nil, false, nil
	}
	if max <= 0 {
		max = 4
	}
	if max > len(g.Image) {
		max = len(g.Image)
	}
	w, h := g.Config.Width, g.Config.Height
	if w <= 0 || h <= 0 || w*h*len(g.Image) > keyframeMaxPx {
		return nil, false, fmt.Errorf("keyframes: gif too large (%dx%d, %d frames)", w, h, len(g.Image))
	}

	frames := compositeFrames(g)
	samples := make([][]uint8, len(frames))
	for i, fr := range frames {
		samples[i] = sampleGray(fr, keyframeSample)
	}
	diffs := make([]float64, len(samples))
	for i := 1; i < len(samples); i++ {
		diffs[i] = meanDiff(samples[i-1], samples[i])
	}
	picked := pickKeyframes(len(frames), diffs, max)

	strip := image.NewRGBA(image.Rect(0, 0, len(picked)*keyframeCell+(len(picked)-1)*keyframeGap, keyframeCell))
	fillWhite(strip)
	for i, idx := range picked {
		drawFit(strip, frames[idx], i*(keyframeCell+keyframeGap), 0, keyframeCell)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, strip, &jpeg.Options{Quality: 82}); err != nil {
		return nil, false, err
	}
	return out.Bytes(), true, nil
}

// compositeFrames replays GIF frames onto a white canvas, so each returned
// image is what the viewer actually sees at that moment. Go's decoder hands back
// per-frame rectangles and disposal hints; drawing them raw would show partial
// frames with holes.
func compositeFrames(g *gif.GIF) []image.Image {
	canvas := image.NewRGBA(image.Rect(0, 0, g.Config.Width, g.Config.Height))
	fillWhite(canvas)
	frames := make([]image.Image, 0, len(g.Image))
	for i, fr := range g.Image {
		if i > 0 && g.Disposal[i-1] == gif.DisposalBackground {
			if b := g.Image[i-1].Bounds().Intersect(canvas.Bounds()); !b.Empty() {
				fillRect(canvas, b, color.White)
			}
		}
		draw.Draw(canvas, fr.Bounds(), fr, fr.Bounds().Min, draw.Over)
		snap := image.NewRGBA(canvas.Bounds())
		draw.Draw(snap, snap.Bounds(), canvas, image.Point{}, draw.Src)
		frames = append(frames, snap)
	}
	return frames
}

// pickKeyframes always keeps frame 0, then the frames whose change from the
// previous frame is largest, spaced out so near-duplicate poses do not eat the
// budget. The final pose is kept when it still differs from the last pick.
func pickKeyframes(n int, diffs []float64, max int) []int {
	if n <= 1 || max <= 0 {
		return []int{0}
	}
	if max > n {
		max = n
	}
	picked := []int{0}
	minGap := n / (max * 2)
	if minGap < 1 {
		minGap = 1
	}
	order := make([]int, 0, n-1)
	for i := 1; i < n; i++ {
		order = append(order, i)
	}
	sortByDiff(order, diffs)
	for _, i := range order {
		if len(picked) >= max || diffs[i] < 0.5 {
			break
		}
		far := true
		for _, p := range picked {
			if absInt(i-p) < minGap {
				far = false
				break
			}
		}
		if far {
			picked = append(picked, i)
		}
	}
	last := n - 1
	if len(picked) < max && last > picked[len(picked)-1] && diffs[last] >= 0.5 {
		picked = append(picked, last)
	}
	for i := 1; i < len(picked); i++ {
		for j := i; j > 0 && picked[j-1] > picked[j]; j-- {
			picked[j-1], picked[j] = picked[j], picked[j-1]
		}
	}
	return picked
}

func sortByDiff(idx []int, diffs []float64) {
	for i := 1; i < len(idx); i++ {
		for j := i; j > 0 && diffs[idx[j-1]] < diffs[idx[j]]; j-- {
			idx[j-1], idx[j] = idx[j], idx[j-1]
		}
	}
}

// sampleGray box-averages one frame into a tiny grayscale grid; frame diffs run
// on this instead of the full image so they are cheap and noise-resistant.
func sampleGray(src image.Image, n int) []uint8 {
	b := src.Bounds()
	out := make([]uint8, n*n)
	for y := 0; y < n; y++ {
		sy0 := b.Min.Y + y*b.Dy()/n
		sy1 := b.Min.Y + (y+1)*b.Dy()/n
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		for x := 0; x < n; x++ {
			sx0 := b.Min.X + x*b.Dx()/n
			sx1 := b.Min.X + (x+1)*b.Dx()/n
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			var sum, cnt uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					r, gg, bb, _ := src.At(sx, sy).RGBA()
					sum += uint64((299*uint64(r>>8) + 587*uint64(gg>>8) + 114*uint64(bb>>8)) / 1000)
					cnt++
				}
			}
			if cnt > 0 {
				out[y*n+x] = uint8(sum / cnt)
			}
		}
	}
	return out
}

func meanDiff(a, b []uint8) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var sum int
	for i := range a {
		if a[i] > b[i] {
			sum += int(a[i] - b[i])
		} else {
			sum += int(b[i] - a[i])
		}
	}
	return float64(sum) / float64(len(a))
}

// drawFit scales src into a square cell, preserving aspect ratio and centering
// it. Box averaging keeps small stickers legible when shrunk.
func drawFit(dst *image.RGBA, src image.Image, ox, oy, cell int) {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return
	}
	dw, dh := cell, cell
	if sw > sh {
		dh = maxInt(1, int(float64(cell)*float64(sh)/float64(sw)+0.5))
	} else {
		dw = maxInt(1, int(float64(cell)*float64(sw)/float64(sh)+0.5))
	}
	ox += (cell - dw) / 2
	oy += (cell - dh) / 2
	for y := 0; y < dh; y++ {
		sy0 := b.Min.Y + y*sh/dh
		sy1 := b.Min.Y + (y+1)*sh/dh
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		for x := 0; x < dw; x++ {
			sx0 := b.Min.X + x*sw/dw
			sx1 := b.Min.X + (x+1)*sw/dw
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			var r, g, bl, a, n uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					r += uint64(cr >> 8)
					g += uint64(cg >> 8)
					bl += uint64(cb >> 8)
					a += uint64(ca >> 8)
					n++
				}
			}
			if n == 0 {
				continue
			}
			dst.SetRGBA(ox+x, oy+y, color.RGBA{
				R: uint8(r / n), G: uint8(g / n), B: uint8(bl / n), A: uint8(a / n),
			})
		}
	}
}

func fillWhite(img *image.RGBA) {
	fillRect(img, img.Bounds(), color.White)
}

func fillRect(img *image.RGBA, r image.Rectangle, c color.Color) {
	draw.Draw(img, r, &image.Uniform{C: c}, image.Point{}, draw.Src)
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
