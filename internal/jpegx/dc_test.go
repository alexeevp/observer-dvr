package jpegx

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// blockMeans computes the mean luma of every 8x8 block of a fully decoded image.
func blockMeans(t *testing.T, img image.Image) (plane []uint8, stride, bw, bh int) {
	t.Helper()
	b := img.Bounds()
	var pix []uint8
	switch m := img.(type) {
	case *image.YCbCr:
		pix, stride = m.Y, m.YStride
	case *image.Gray:
		pix, stride = m.Pix, m.Stride
	default:
		t.Fatalf("unexpected image type %T", img)
	}
	bw, bh = (b.Dx()+7)/8, (b.Dy()+7)/8
	out := make([]uint8, bw*bh)
	for by := 0; by < bh; by++ {
		for bx := 0; bx < bw; bx++ {
			sum, n := 0, 0
			for y := by * 8; y < min(by*8+8, b.Dy()); y++ {
				for x := bx * 8; x < min(bx*8+8, b.Dx()); x++ {
					sum += int(pix[y*stride+x])
					n++
				}
			}
			out[by*bw+bx] = uint8((sum + n/2) / n)
		}
	}
	return out, bw, bw, bh
}

func compareDC(t *testing.T, name string, data []byte) {
	t.Helper()
	full, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: full decode: %v", name, err)
	}
	want, _, bw, bh := blockMeans(t, full)
	got, err := LumaDC(data)
	if err != nil {
		t.Fatalf("%s: LumaDC: %v", name, err)
	}
	if got.Bounds().Dx() != bw || got.Bounds().Dy() != bh {
		t.Fatalf("%s: size %v, want %dx%d", name, got.Bounds(), bw, bh)
	}
	// Edge blocks of images whose size is not a multiple of 8 include padding
	// pixels in their DC value, so only full blocks are compared exactly.
	b := full.Bounds()
	fw, fh := b.Dx()/8, b.Dy()/8
	sumDiff, maxDiff, n := 0, 0, 0
	for y := 0; y < fh; y++ {
		for x := 0; x < fw; x++ {
			d := int(got.Pix[y*got.Stride+x]) - int(want[y*bw+x])
			if d < 0 {
				d = -d
			}
			sumDiff += d
			maxDiff = max(maxDiff, d)
			n++
		}
	}
	mean := float64(sumDiff) / float64(n)
	if mean > 0.8 || maxDiff > 3 {
		t.Fatalf("%s: mean diff %.2f, max diff %d", name, mean, maxDiff)
	}
	t.Logf("%s: %dx%d blocks, mean diff %.2f, max diff %d", name, bw, bh, mean, maxDiff)
}

func TestLumaDCFixtures(t *testing.T) {
	// Fixtures made with libjpeg's cjpeg: 4:2:0, 4:2:2 and 4:4:4 sampling,
	// grayscale, restart intervals and optimized Huffman tables.
	files, _ := filepath.Glob("testdata/*.jpg")
	if len(files) == 0 {
		t.Fatal("no fixtures")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(f) == "progressive.jpg" {
			if _, err := LumaDC(data); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("progressive: err = %v, want unsupported", err)
			}
			continue
		}
		compareDC(t, filepath.Base(f), data)
	}
}

func TestLumaDCGoEncoder(t *testing.T) {
	data := camFrame(640, 480)
	compareDC(t, "go-encoded", data)
	// Typical MJPEG camera frame: no DHT segment, standard tables implied.
	stripped := stripDHT(data)
	a, err := LumaDC(stripped)
	if err != nil {
		t.Fatalf("frame without DHT: %v", err)
	}
	b, _ := LumaDC(data)
	if !bytes.Equal(a.Pix, b.Pix) {
		t.Fatal("frame without DHT decoded differently")
	}
}

// Broken input must return an error, never panic.
func TestLumaDCCorrupt(t *testing.T) {
	data := camFrame(320, 240)
	r := rand.New(rand.NewSource(3))
	for i := 0; i < 2000; i++ {
		c := append([]byte(nil), data...)
		switch i % 3 {
		case 0:
			c = c[:r.Intn(len(c))]
		default:
			for k := 0; k < 1+r.Intn(8); k++ {
				c[r.Intn(len(c))] = byte(r.Intn(256))
			}
		}
		_, _ = LumaDC(c)
	}
}

func camFrame(w, h int) []byte {
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	r := rand.New(rand.NewSource(1))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Y[y*img.YStride+x] = uint8(60 + x*80/w + y*40/h + r.Intn(12) + (x/40+y/40)%2*30)
		}
	}
	for i := range img.Cb {
		img.Cb[i], img.Cr[i] = uint8(120+r.Intn(4)), uint8(132+r.Intn(4))
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, img, &jpeg.Options{Quality: 85})
	return b.Bytes()
}

func BenchmarkFullDecode720(b *testing.B) {
	data := camFrame(1280, 720)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = jpeg.Decode(bytes.NewReader(data))
	}
}

func BenchmarkLumaDC720(b *testing.B) {
	data := camFrame(1280, 720)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = LumaDC(data)
	}
}

func FuzzLumaDC(f *testing.F) {
	files, _ := filepath.Glob("testdata/*.jpg")
	for _, p := range files {
		if data, err := os.ReadFile(p); err == nil {
			f.Add(data)
		}
	}
	f.Add(stripDHT(camFrame(64, 48)))
	f.Fuzz(func(t *testing.T, data []byte) {
		img, err := LumaDC(data)
		if err == nil && (img.Bounds().Dx() == 0 || img.Bounds().Dy() == 0) {
			t.Fatal("empty image without error")
		}
	})
}
