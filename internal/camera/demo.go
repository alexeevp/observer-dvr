package camera

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"time"

	"observer/internal/config"
	"observer/internal/v4l2"
)

var demoSizes = []v4l2.Size{{Width: 640, Height: 480}, {Width: 320, Height: 240}}

// demoSession produces synthetic frames: a static gradient with a bright box
// that crosses the scene for 8 seconds every 40 seconds. It lets the web UI,
// motion detection, recording and notifications be tried without hardware.
func (w *worker) demoSession(ctx context.Context) error {
	cs := w.settings()
	size := pickSize(demoSizes, v4l2.Size{Width: cs.Width, Height: cs.Height})
	if cs.Width != size.Width || cs.Height != size.Height {
		cs.Width, cs.Height = size.Width, size.Height
		_ = w.m.cfg.Update(func(c *config.Config) {
			if cc, ok := c.Cameras[w.key]; ok {
				cc.Width, cc.Height = size.Width, size.Height
			}
		})
		w.cfg.Store(&cs)
	}
	w.mu.Lock()
	w.format = "DEMO"
	w.size = size
	w.sizes = demoSizes
	w.hasBrightness = true
	w.mu.Unlock()
	w.setOnline()
	w.lg().Info("demo capture started", "size", size.String(), "fps", cs.FPS)

	phase := time.Duration(0)
	if w.key == "demo-2" {
		phase = 20 * time.Second
	}
	t0 := time.Now().Add(-phase)
	period := time.Second / time.Duration(cs.FPS)
	return w.loop(ctx, cs.FPS, func(want func() bool) ([]byte, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(period):
		}
		if !want() {
			return nil, nil
		}
		s := w.settings()
		base := 60
		if !s.AutoBrightness {
			base = 20 + s.Brightness
		}
		img := image.NewYCbCr(image.Rect(0, 0, size.Width, size.Height), image.YCbCrSubsampleRatio420)
		for y := 0; y < size.Height; y++ {
			for x := 0; x < size.Width; x++ {
				img.Y[y*img.YStride+x] = uint8(base + x*60/size.Width + y*40/size.Height)
			}
		}
		for i := range img.Cb {
			img.Cb[i], img.Cr[i] = 120, 132
		}
		el := time.Since(t0) % (40 * time.Second)
		if el >= 10*time.Second && el < 18*time.Second {
			p := float64(el-10*time.Second) / float64(8*time.Second)
			bw, bh := size.Width/6, size.Height/3
			bx := int(p * float64(size.Width-bw))
			by := size.Height / 3
			for y := by; y < by+bh; y++ {
				for x := bx; x < bx+bw; x++ {
					img.Y[y*img.YStride+x] = 235
				}
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	})
}
