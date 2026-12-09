package motion

import (
	"bytes"
	"image"
	"image/jpeg"
	"math/rand"
	"testing"

	"github.com/alexeevp/observer-dvr/internal/jpegx"
)

func encodeScene(t *testing.T, w, h, boxX int) []byte {
	t.Helper()
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	r := rand.New(rand.NewSource(5))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := 70 + x*60/w + y*40/h + r.Intn(10)
			if boxX >= 0 && x >= boxX && x < boxX+160 && y >= 200 && y < 440 {
				v = 220
			}
			img.Y[y*img.YStride+x] = uint8(v)
		}
	}
	for i := range img.Cb {
		img.Cb[i], img.Cr[i] = 128, 128
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The motion threshold is a share of the 160x120 grid. Fast DC
// analysis must count roughly the same changed pixels as a full decode.
func TestDCMatchesFullDecode(t *testing.T) {
	a := encodeScene(t, 1280, 720, -1)
	b := encodeScene(t, 1280, 720, 500)

	var full, fast Detector
	var nf, nd int
	for _, data := range [][]byte{a, b} {
		img, _ := jpeg.Decode(bytes.NewReader(data))
		nf, _ = full.Check(img, nil, 25)
		g, err := jpegx.LumaDC(data)
		if err != nil {
			t.Fatal(err)
		}
		nd, _ = fast.Check(g, nil, 25)
	}
	// 160x240 px box = 20x40 grid cells = 800 pixels.
	if nf < 700 || nf > 900 || nd < 700 || nd > 900 {
		t.Fatalf("box: full=%d dc=%d, want about 800", nf, nd)
	}
	t.Logf("box: full decode %d px, DC %d px", nf, nd)

	// Static noisy scene: no motion with either method.
	var f2, d2 Detector
	for i := 0; i < 2; i++ {
		img, _ := jpeg.Decode(bytes.NewReader(a))
		n1, _ := f2.Check(img, nil, 25)
		g, _ := jpegx.LumaDC(a)
		n2, _ := d2.Check(g, nil, 25)
		if n1 != 0 || n2 != 0 {
			t.Fatalf("static: full=%d dc=%d", n1, n2)
		}
	}
}
