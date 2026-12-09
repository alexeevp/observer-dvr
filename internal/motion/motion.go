// Package motion implements a cheap frame-difference motion detector.
//
// Every analysed frame is reduced to a 160x120 grayscale image by box
// averaging (which also removes most sensor noise). The detector counts the
// pixels whose brightness changed by more than the sensitivity threshold
// compared to the previous analysed frame. The global brightness shift
// between frames (the median difference, so a large moving object does not
// skew it) is subtracted first, so auto exposure adjustments and clouds do
// not trigger alerts.
//
// Detection can be limited to zones: rectangles in frame-relative
// coordinates. Pixels outside every zone are ignored, both for counting
// changes and for the brightness shift.
package motion

import "image"

// Analysis resolution. Motion thresholds are expressed in these pixels.
const (
	Width  = 160
	Height = 120
	Pixels = Width * Height
)

// Downscale converts an image to a Width x Height grayscale buffer.
func Downscale(img image.Image) []uint8 {
	out := make([]uint8, Pixels)
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw < Width || sh < Height {
		// Nearest-neighbour upscaling, e.g. the 160x90 DC image of a 720p frame.
		g, isGray := img.(*image.Gray)
		for y := 0; y < Height; y++ {
			sy := b.Min.Y + y*sh/Height
			for x := 0; x < Width; x++ {
				sx := b.Min.X + x*sw/Width
				if isGray {
					out[y*Width+x] = g.Pix[(sy-g.Rect.Min.Y)*g.Stride+sx-g.Rect.Min.X]
				} else {
					out[y*Width+x] = luma(img, sx, sy)
				}
			}
		}
		return out
	}
	var plane []uint8
	stride := 0
	switch m := img.(type) {
	case *image.YCbCr:
		plane, stride = m.Y, m.YStride
	case *image.Gray:
		plane, stride = m.Pix, m.Stride
	}
	for oy := 0; oy < Height; oy++ {
		y0, y1 := oy*sh/Height, (oy+1)*sh/Height
		for ox := 0; ox < Width; ox++ {
			x0, x1 := ox*sw/Width, (ox+1)*sw/Width
			sum, n := 0, 0
			// Sample every second pixel in both directions; still plenty.
			for y := y0; y < y1; y += 2 {
				if plane != nil {
					row := plane[y*stride:]
					for x := x0; x < x1; x += 2 {
						sum += int(row[x])
						n++
					}
				} else {
					for x := x0; x < x1; x += 2 {
						sum += int(luma(img, b.Min.X+x, b.Min.Y+y))
						n++
					}
				}
			}
			if n > 0 {
				out[oy*Width+ox] = uint8(sum / n)
			}
		}
	}
	return out
}

func luma(img image.Image, x, y int) uint8 {
	r, g, b, _ := img.At(x, y).RGBA()
	return uint8((19595*r + 38470*g + 7471*b + 1<<15) >> 24)
}

// Zone is a detection rectangle in frame-relative coordinates (0..1).
type Zone struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// Mask selects the analysis pixels taking part in detection. A nil Mask
// means the whole frame.
type Mask []bool

// NewMask rasterizes zones onto the analysis grid. A pixel belongs to the
// mask when its centre lies inside a zone; every non-empty zone covers at
// least one pixel. No zones give a nil (whole frame) mask.
func NewMask(zones []Zone) Mask {
	if len(zones) == 0 {
		return nil
	}
	m := make(Mask, Pixels)
	for _, z := range zones {
		x0, x1 := span(z.X, z.W, Width)
		y0, y1 := span(z.Y, z.H, Height)
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				m[y*Width+x] = true
			}
		}
	}
	return m
}

// span converts a relative interval to grid cells [lo, hi).
func span(pos, size float64, n int) (lo, hi int) {
	lo = int(pos*float64(n) + 0.5)
	hi = int((pos+size)*float64(n) + 0.5)
	lo = max(0, min(lo, n-1))
	hi = max(lo+1, min(hi, n))
	return lo, hi
}

// Area returns the number of analysis pixels in the mask.
func (m Mask) Area() int {
	if m == nil {
		return Pixels
	}
	n := 0
	for _, on := range m {
		if on {
			n++
		}
	}
	return n
}

// Diff returns the number of pixels inside the mask that changed by more
// than threshold.
func Diff(prev, cur []uint8, mask Mask, threshold int) int {
	if len(prev) != len(cur) || len(cur) == 0 || (mask != nil && len(mask) != len(cur)) {
		return 0
	}
	// Histogram of differences, offset by 255.
	var hist [511]int
	n := 0
	for i := range cur {
		if mask != nil && !mask[i] {
			continue
		}
		hist[int(cur[i])-int(prev[i])+255]++
		n++
	}
	if n == 0 {
		return 0
	}
	shift, seen := 0, 0
	for v, c := range hist {
		seen += c
		if 2*seen >= n {
			shift = v - 255
			break
		}
	}
	changed := 0
	for i := range cur {
		if mask != nil && !mask[i] {
			continue
		}
		d := int(cur[i]) - int(prev[i]) - shift
		if d < 0 {
			d = -d
		}
		if d > threshold {
			changed++
		}
	}
	return changed
}

// Detector compares each analysed frame to the previous one.
type Detector struct {
	prev []uint8
}

// Reset forgets the previous frame (used after camera start or control changes).
func (d *Detector) Reset() { d.prev = nil }

// Check returns the number of changed pixels inside the mask. ok is false
// for the first frame after a reset, when there is nothing to compare with.
// The whole frame is kept, so a mask change needs no reset.
func (d *Detector) Check(img image.Image, mask Mask, threshold int) (changed int, ok bool) {
	cur := Downscale(img)
	if d.prev == nil {
		d.prev = cur
		return 0, false
	}
	changed = Diff(d.prev, cur, mask, threshold)
	d.prev = cur
	return changed, true
}
