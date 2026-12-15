package photo

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestShrink(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	for y := 0; y < 2000; y++ {
		for x := 0; x < 3000; x++ {
			src.Set(x, y, color.RGBA{200, 100, 50, 255})
		}
	}
	var in bytes.Buffer
	png.Encode(&in, src)
	out, err := Shrink(in.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 1280 || b.Dy() != 853 {
		t.Errorf("size %v", b)
	}
	if r, g, _, _ := img.At(600, 400).RGBA(); r>>8 < 190 || g>>8 > 110 {
		t.Errorf("colour changed: %d %d", r>>8, g>>8)
	}
	// Small pictures keep their size.
	small := image.NewRGBA(image.Rect(0, 0, 40, 30))
	in.Reset()
	png.Encode(&in, small)
	if out, _ := Shrink(in.Bytes()); out == nil {
		t.Fatal("small picture")
	} else if img, _ := jpeg.Decode(bytes.NewReader(out)); img.Bounds().Dx() != 40 {
		t.Errorf("small size %v", img.Bounds())
	}
	if _, err := Shrink([]byte("hello")); err == nil {
		t.Error("text is not a picture")
	}
}
