package motion

import (
	"image"
	"testing"
)

func frame(level uint8, boxX int) *image.YCbCr {
	img := image.NewYCbCr(image.Rect(0, 0, 640, 480), image.YCbCrSubsampleRatio420)
	for i := range img.Y {
		img.Y[i] = level
	}
	if boxX >= 0 {
		for y := 100; y < 200; y++ {
			for x := boxX; x < boxX+100; x++ {
				img.Y[y*img.YStride+x] = 250
			}
		}
	}
	return img
}

func TestDetector(t *testing.T) {
	var d Detector
	if _, ok := d.Check(frame(100, -1), 25); ok {
		t.Fatal("first frame must not be comparable")
	}
	if n, _ := d.Check(frame(100, -1), 25); n != 0 {
		t.Fatalf("static scene: %d changed pixels", n)
	}
	// A global brightness change (auto exposure) must not count as motion.
	if n, _ := d.Check(frame(140, -1), 25); n != 0 {
		t.Fatalf("brightness shift: %d changed pixels", n)
	}
	// A 100x100 box on a 640x480 frame is 25x25 = 625 analysis pixels.
	n, _ := d.Check(frame(140, 300), 25)
	if n < 550 || n > 700 {
		t.Fatalf("box appeared: %d changed pixels", n)
	}
}
