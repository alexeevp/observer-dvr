package jpegx

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func sampleJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 5), uint8(x + y), 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// stripDHT removes every DHT segment, imitating a typical MJPEG camera frame.
func stripDHT(b []byte) []byte {
	out := append([]byte{}, b[:2]...)
	i := 2
	for i+4 <= len(b) {
		m := b[i+1]
		if m == 0xDA {
			return append(out, b[i:]...)
		}
		n := 2 + (int(b[i+2])<<8 | int(b[i+3]))
		if m != 0xC4 {
			out = append(out, b[i:i+n]...)
		}
		i += n
	}
	return out
}

func TestFixMJPEG(t *testing.T) {
	orig := sampleJPEG(t)
	want, err := jpeg.Decode(bytes.NewReader(orig))
	if err != nil {
		t.Fatal(err)
	}
	stripped := stripDHT(orig)
	if _, err := jpeg.Decode(bytes.NewReader(stripped)); err == nil {
		t.Fatal("expected decoding without DHT to fail")
	}
	fixed := FixMJPEG(stripped)
	got, err := jpeg.Decode(bytes.NewReader(fixed))
	if err != nil {
		t.Fatalf("decode fixed: %v", err)
	}
	if !bytes.Equal(got.(*image.YCbCr).Y, want.(*image.YCbCr).Y) {
		t.Fatal("decoded pixels differ")
	}
	if !bytes.Equal(FixMJPEG(orig), orig) {
		t.Fatal("frame with DHT must stay unchanged")
	}
}

func TestYUYVAndThumb(t *testing.T) {
	w, h := 64, 48
	data := make([]byte, w*h*2)
	for i := range data {
		data[i] = byte(i)
	}
	j, err := YUYVToJPEG(data, w, h, 80)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(j))
	if err != nil {
		t.Fatal(err)
	}
	th, err := Thumbnail(img, 32, 32)
	if err != nil {
		t.Fatal(err)
	}
	ti, _ := jpeg.Decode(bytes.NewReader(th))
	if ti.Bounds().Dx() != 32 || ti.Bounds().Dy() != 24 {
		t.Fatalf("thumbnail size %v", ti.Bounds())
	}
}
