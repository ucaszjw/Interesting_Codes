package media

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"testing"
)

// buildGIF makes a tiny animation whose frames are the given solid colors.
func buildGIF(t *testing.T, colors ...color.Color) []byte {
	t.Helper()
	pal := color.Palette{color.Black}
	frames := make([]*image.Paletted, len(colors))
	for i, c := range colors {
		pal = append(pal, c)
		fr := image.NewPaletted(image.Rect(0, 0, 64, 64), pal)
		for p := range fr.Pix {
			fr.Pix[p] = uint8(i + 1)
		}
		frames[i] = fr
	}
	g := &gif.GIF{
		Image:  frames,
		Delay:  make([]int, len(frames)),
		Config: image.Config{ColorModel: pal, Width: 64, Height: 64},
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

func TestStickerKeyframesLaysOutDistinctFrames(t *testing.T) {
	data := buildGIF(t, color.RGBA{R: 255, A: 255}, color.RGBA{G: 255, A: 255}, color.RGBA{B: 255, A: 255})

	sheet, animated, err := StickerKeyframes(data, 4)
	if err != nil {
		t.Fatal(err)
	}
	if !animated {
		t.Fatal("animated = false, want true")
	}
	img, err := jpeg.Decode(bytes.NewReader(sheet))
	if err != nil {
		t.Fatalf("decode strip: %v", err)
	}
	wantW := 3*keyframeCell + 2*keyframeGap
	if b := img.Bounds(); b.Dx() != wantW || b.Dy() != keyframeCell {
		t.Errorf("strip = %dx%d, want %dx%d", b.Dx(), b.Dy(), wantW, keyframeCell)
	}
}

func TestStickerKeyframesSkipsStillGIF(t *testing.T) {
	if _, animated, err := StickerKeyframes(buildGIF(t, color.White), 4); err != nil || animated {
		t.Fatalf("still gif: animated=%v err=%v", animated, err)
	}
}

func TestStickerKeyframesSkipsNonGIF(t *testing.T) {
	if _, animated, err := StickerKeyframes([]byte("\x89PNG\r\n\x1a\nnot really"), 4); err != nil || animated {
		t.Fatalf("non-gif: animated=%v err=%v", animated, err)
	}
}

func TestStickerKeyframesKeepsSinglePoseShort(t *testing.T) {
	// Frames 1..9 are identical; only the last one changes. The picker should
	// keep the opening pose and the punchline, not ten duplicates.
	colors := make([]color.Color, 10)
	for i := range colors {
		colors[i] = color.White
	}
	colors[9] = color.Black
	sheet, animated, err := StickerKeyframes(buildGIF(t, colors...), 4)
	if err != nil || !animated {
		t.Fatalf("animated=%v err=%v", animated, err)
	}
	img, err := jpeg.Decode(bytes.NewReader(sheet))
	if err != nil {
		t.Fatal(err)
	}
	if got, max := img.Bounds().Dx(), 2*keyframeCell+keyframeGap; got > max {
		t.Errorf("strip width %d, want at most %d (opening + punchline)", got, max)
	}
}
