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
	if _, ok := d.Check(frame(100, -1), nil, 25); ok {
		t.Fatal("first frame must not be comparable")
	}
	if n, _ := d.Check(frame(100, -1), nil, 25); n != 0 {
		t.Fatalf("static scene: %d changed pixels", n)
	}
	// A global brightness change (auto exposure) must not count as motion.
	if n, _ := d.Check(frame(140, -1), nil, 25); n != 0 {
		t.Fatalf("brightness shift: %d changed pixels", n)
	}
	// A 100x100 box on a 640x480 frame is 25x25 = 625 analysis pixels.
	n, _ := d.Check(frame(140, 300), nil, 25)
	if n < 550 || n > 700 {
		t.Fatalf("box appeared: %d changed pixels", n)
	}
}

func TestMask(t *testing.T) {
	if m := NewMask(nil); m != nil || m.Area() != Pixels {
		t.Fatal("no zones must mean the whole frame")
	}
	m := NewMask([]Zone{{X: 0, Y: 0, W: 0.5, H: 0.5}, {X: 0.25, Y: 0.25, W: 0.5, H: 0.5}})
	// Two 80x60 rectangles overlapping by 40x30.
	if got, want := m.Area(), 2*80*60-40*30; got != want {
		t.Fatalf("area %d, want %d", got, want)
	}
	if NewMask([]Zone{{X: 0.999, Y: 0.999, W: 0.0001, H: 0.0001}}).Area() != 1 {
		t.Fatal("a tiny zone must still cover one pixel")
	}
}

func TestDetectorZones(t *testing.T) {
	// The box at x=300..400, y=100..200 of a 640x480 frame is grid cells
	// x=75..100, y=25..50.
	inside := NewMask([]Zone{{X: 0.4, Y: 0.1, W: 0.3, H: 0.4}})
	outside := NewMask([]Zone{{X: 0, Y: 0.6, W: 1, H: 0.4}})
	for _, tc := range []struct {
		name     string
		mask     Mask
		min, max int
	}{
		{"inside", inside, 550, 700},
		{"outside", outside, 0, 0},
	} {
		var d Detector
		d.Check(frame(100, -1), tc.mask, 25)
		n, _ := d.Check(frame(100, 300), tc.mask, 25)
		if n < tc.min || n > tc.max {
			t.Errorf("%s: %d changed pixels, want %d..%d", tc.name, n, tc.min, tc.max)
		}
	}
}

// A brightness change outside the zones must not shift the zone baseline.
func TestShiftUsesMaskOnly(t *testing.T) {
	prev := make([]uint8, Pixels)
	cur := make([]uint8, Pixels)
	for i := range prev {
		prev[i], cur[i] = 100, 100
	}
	// The bottom half (outside the zone) gets much brighter.
	for i := Pixels / 2; i < Pixels; i++ {
		cur[i] = 250
	}
	top := NewMask([]Zone{{X: 0, Y: 0, W: 1, H: 0.5}})
	if n := Diff(prev, cur, top, 25); n != 0 {
		t.Fatalf("%d changed pixels in the unchanged zone", n)
	}
}

func BenchmarkDiff(b *testing.B) {
	prev := make([]uint8, Pixels)
	cur := make([]uint8, Pixels)
	for i := range cur {
		prev[i], cur[i] = uint8(i), uint8(i*7)
	}
	zone := NewMask([]Zone{{X: 0.2, Y: 0.2, W: 0.5, H: 0.5}})
	b.Run("frame", func(b *testing.B) {
		for b.Loop() {
			Diff(prev, cur, nil, 25)
		}
	})
	b.Run("zone", func(b *testing.B) {
		for b.Loop() {
			Diff(prev, cur, zone, 25)
		}
	})
}
