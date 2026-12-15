// Package photo turns a picture (a phone photo or one from a recipe
// website) into a JPEG small enough to store and to show in a chat.
package photo

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // decoders
	"image/jpeg"
	_ "image/png"
)

// MaxSide is the longest side of a stored photo, in pixels.
const MaxSide = 1280

// MaxInput is the largest picture accepted.
const MaxInput = 25 << 20

// Shrink decodes a JPEG, PNG or GIF and returns it as a JPEG no larger than
// MaxSide on its longest side.
func Shrink(data []byte) ([]byte, error) {
	if len(data) > MaxInput {
		return nil, fmt.Errorf("picture is %d MB; at most %d MB", len(data)>>20, MaxInput>>20)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("not a picture this can read (JPEG, PNG or GIF)")
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return nil, errors.New("empty picture")
	}
	scale := 1.0
	if long := max(w, h); long > MaxSide {
		scale = float64(MaxSide) / float64(long)
	}
	dst := shrink(src, max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale)))
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 82}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// shrink scales src down to w×h, each pixel the average of the source
// pixels it covers (a box filter: no jagged edges when making it smaller).
func shrink(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		y0, y1 := b.Min.Y+y*sh/h, b.Min.Y+(y+1)*sh/h
		if y1 == y0 {
			y1++
		}
		for x := 0; x < w; x++ {
			x0, x1 := b.Min.X+x*sw/w, b.Min.X+(x+1)*sw/w
			if x1 == x0 {
				x1++
			}
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					r, g, bl, a, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca), n+1
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / n >> 8), uint8(g / n >> 8), uint8(bl / n >> 8), uint8(a / n >> 8)})
		}
	}
	return dst
}
