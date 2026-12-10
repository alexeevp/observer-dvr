package camera

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
	"github.com/alexeevp/observer-dvr/internal/jpegx"
	"github.com/alexeevp/observer-dvr/internal/motion"
	"github.com/alexeevp/observer-dvr/internal/v4l2"
)

const (
	warmup        = 4 * time.Second // ignore motion after (re)start while exposure settles
	controlSettle = 3 * time.Second // ignore motion after brightness changes
	maxMisses     = 5               // seconds without frames before reconnecting

	// Reconnect delays double from retryMin up to retryMax. A session that
	// lasted stableSession starts the sequence over.
	retryMin      = time.Second
	retryMax      = 5 * time.Minute
	stableSession = 30 * time.Second
)

var errRestart = errors.New("restart requested")

type worker struct {
	m       *Manager
	id      string
	key     string
	link    string
	node    string
	devInfo v4l2.Info
	network bool // HTTP MJPEG camera configured by URL

	cancel  context.CancelFunc
	restart chan struct{}

	latest      atomic.Pointer[Frame]
	cfg         atomic.Pointer[config.Camera]
	resetDetect atomic.Bool
	recording   atomic.Bool // an incident is being written

	mu            sync.Mutex
	online        bool
	lastErr       string
	format        string
	size          v4l2.Size
	sizes         []v4l2.Size
	hasBrightness bool
	dev           *v4l2.Device

	// Owned by the capture goroutine.
	det         motion.Detector
	mask        motion.Mask   // detection mask built from maskZones
	maskZones   []motion.Zone // zones the mask was built from
	maskArea    int           // analysis pixels in mask
	rec         recorder
	lastDetect  time.Time
	warmupUntil time.Time
	decodeErrs  int
	fullDecode  bool // camera JPEGs need the full decoder (see analysisImage)
	paused      bool // monitoring was off for the previous frame
}

func newWorker(m *Manager, d devNode, info v4l2.Info) *worker {
	w := &worker{
		m: m, id: idFor(d.key), key: d.key, link: d.link, node: d.node, devInfo: info,
		restart: make(chan struct{}, 1), network: d.network,
	}
	title := info.Card
	if title == "" {
		title = d.key
	}
	s := m.cfg.Camera(d.key, title)
	w.cfg.Store(&s)
	w.rec.w = w
	return w
}

func (w *worker) settings() config.Camera { return *w.cfg.Load() }

func (w *worker) setSettings(s config.Camera) { w.cfg.Store(&s) }

// lg returns a logger tagged with the current camera title.
func (w *worker) lg() *slog.Logger { return w.m.log.With("camera", w.title()) }

func (w *worker) title() string { return w.settings().Title }

func (w *worker) stop() {
	if w.cancel != nil {
		w.cancel()
	}
}

func (w *worker) requestRestart() {
	select {
	case w.restart <- struct{}{}:
	default:
	}
}

func (w *worker) isOnline() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.online
}

func (w *worker) supportsSize(s v4l2.Size) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, x := range w.sizes {
		if x == s {
			return true
		}
	}
	return false
}

func (w *worker) info() Info {
	s := w.settings()
	w.mu.Lock()
	defer w.mu.Unlock()
	res := make([]string, 0, len(w.sizes))
	for _, sz := range w.sizes {
		res = append(res, sz.String())
	}
	var last int64
	if f := w.latest.Load(); f != nil {
		last = f.Time.UnixMilli()
	}
	typ := w.devInfo.Driver
	if w.devInfo.Card != "" {
		typ += " · " + w.devInfo.Card
	}
	node := w.node
	if node == w.link || w.network {
		node = ""
	}
	if s.Password != "" {
		s.Password = config.SecretMask
	}
	return Info{
		ID: w.id, Title: s.Title, Device: w.link, Node: node, Type: typ, Network: w.network,
		Online: w.online, Error: w.lastErr, Format: w.format,
		Width: w.size.Width, Height: w.size.Height, Resolutions: res,
		HasBrightness: w.hasBrightness, LastFrame: last, Recording: w.recording.Load(), Settings: s,
	}
}

// run captures until ctx is cancelled; w.cancel must be set by the caller.
// A failed session is retried after a delay that doubles up to retryMax; a
// restart request (settings saved, camera turned on) retries at once. Only
// a new error is logged as a warning, so a camera that stays away does not
// flood the log.
func (w *worker) run(ctx context.Context) {
	delay := retryMin
	logged := "" // error already logged in the current run of failures
	capped := false
	reset := func() { delay, logged, capped = retryMin, "", false }
	for {
		if !w.settings().Enabled {
			w.setOff()
			select {
			case <-ctx.Done():
				return
			case <-w.restart:
			}
			reset()
			continue
		}
		start := time.Now()
		var err error
		switch {
		case w.network:
			err = w.httpSession(ctx)
		case w.m.demo:
			err = w.demoSession(ctx)
		default:
			err = w.session(ctx)
		}
		w.rec.close()
		w.mu.Lock()
		w.online = false
		if err != nil && !errors.Is(err, errRestart) && ctx.Err() == nil {
			w.lastErr = err.Error()
		}
		w.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRestart) {
			reset()
			continue
		}
		if time.Since(start) >= stableSession {
			reset()
		}
		msg := "session ended"
		if err != nil {
			msg = err.Error()
		}
		switch {
		case msg != logged:
			w.lg().Warn("capture stopped, retrying", "err", msg, "in", delay)
			logged = msg
		case delay == retryMax && !capped:
			w.lg().Info("camera still unavailable, retrying every "+retryMax.String(), "err", msg)
			capped = true
		default:
			w.lg().Debug("capture stopped, retrying", "err", msg, "in", delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(delay*2, retryMax)
		case <-w.restart:
			reset()
		}
	}
}

// setOff marks a camera turned off in its settings: not capturing, no error.
func (w *worker) setOff() {
	w.mu.Lock()
	w.online = false
	w.lastErr = ""
	w.mu.Unlock()
	w.latest.Store(nil)
}

var preferredSizes = []v4l2.Size{{Width: 1280, Height: 720}, {Width: 640, Height: 480}}

func pickSize(sizes []v4l2.Size, want v4l2.Size) v4l2.Size {
	if len(sizes) == 0 {
		if want.Width > 0 {
			return want
		}
		return v4l2.Size{Width: 640, Height: 480}
	}
	for _, s := range sizes {
		if s == want {
			return s
		}
	}
	for _, p := range preferredSizes {
		for _, s := range sizes {
			if s == p {
				return s
			}
		}
	}
	best := sizes[0]
	for _, s := range sizes {
		if s.Width <= 1280 && s.Width*s.Height > best.Width*best.Height {
			best = s
		}
	}
	return best
}

func (w *worker) session(ctx context.Context) error {
	dev, err := v4l2.Open(w.node)
	if err != nil {
		return err
	}
	defer func() {
		w.mu.Lock()
		w.dev = nil
		w.mu.Unlock()
		dev.Close()
	}()

	var pix uint32
	formats := dev.Formats()
	for _, want := range []uint32{v4l2.PixFmtMJPEG, v4l2.PixFmtJPEG, v4l2.PixFmtYUYV} {
		if slices.Contains(formats, want) {
			pix = want
			break
		}
	}
	if pix == 0 {
		names := ""
		for _, f := range formats {
			names += v4l2.FourCCString(f) + " "
		}
		return fmt.Errorf("no supported pixel format (camera offers: %s)", names)
	}

	cs := w.settings()
	sizes := dev.FrameSizes(pix)
	size := pickSize(sizes, v4l2.Size{Width: cs.Width, Height: cs.Height})
	if err := dev.SetFormat(pix, size); err != nil {
		return err
	}
	w.rememberSize(dev.Size)
	if err := dev.SetFPS(cs.FPS); err != nil {
		w.lg().Debug("cannot set frame rate, throttling in software", "err", err)
	}
	_, hasBrightness := dev.QueryControl(v4l2.CIDBrightness)

	w.mu.Lock()
	w.dev = dev
	w.format = "MJPEG"
	if pix == v4l2.PixFmtYUYV {
		w.format = "YUYV"
	}
	w.size = dev.Size
	w.sizes = sizes
	if len(w.sizes) == 0 {
		w.sizes = []v4l2.Size{dev.Size}
	}
	w.hasBrightness = hasBrightness
	w.mu.Unlock()

	w.applyControls(dev, w.settings())
	if err := dev.Start(4); err != nil {
		return err
	}
	w.setOnline()
	w.lg().Info("capture started", "format", v4l2.FourCCString(pix), "size", dev.Size.String(), "fps", cs.FPS)

	yuyv := pix == v4l2.PixFmtYUYV
	sz := dev.Size
	return w.loop(ctx, cs.FPS, func(want func() bool) ([]byte, error) {
		data, err := dev.ReadFrame(time.Second, want)
		if err != nil || data == nil {
			return nil, err
		}
		if yuyv {
			return jpegx.YUYVToJPEG(data, sz.Width, sz.Height, 80)
		}
		return jpegx.FixMJPEG(data), nil
	})
}

// rememberSize saves the negotiated frame size so the UI shows the real
// value. Only Width and Height are changed: other settings may have been
// updated through the API since the session started.
func (w *worker) rememberSize(sz v4l2.Size) {
	if s := w.settings(); s.Width == sz.Width && s.Height == sz.Height {
		return
	}
	_ = w.m.cfg.Update(func(c *config.Config) {
		if cc, ok := c.Cameras[w.key]; ok {
			cc.Width, cc.Height = sz.Width, sz.Height
		}
	})
	for {
		old := w.cfg.Load()
		s := *old
		s.Width, s.Height = sz.Width, sz.Height
		if w.cfg.CompareAndSwap(old, &s) {
			return
		}
	}
}

func (w *worker) setOnline() {
	w.mu.Lock()
	w.online = true
	w.lastErr = ""
	w.mu.Unlock()
}

// applyControls maps the AutoBrightness/Brightness settings onto V4L2
// controls. Auto: brightness at the camera default plus automatic exposure
// and gain. Manual: brightness set to the configured percentage.
func (w *worker) applyControls(dev *v4l2.Device, cs config.Camera) {
	if c, ok := dev.QueryControl(v4l2.CIDBrightness); ok {
		v := c.Default
		if !cs.AutoBrightness {
			v = c.Min + int32(int64(c.Max-c.Min)*int64(cs.Brightness)/100)
			if c.Step > 1 {
				v = c.Min + (v-c.Min)/c.Step*c.Step
			}
		}
		if err := dev.SetControl(v4l2.CIDBrightness, v); err != nil {
			w.lg().Debug("cannot set brightness", "err", err)
		}
	}
	if cs.AutoBrightness {
		if _, ok := dev.QueryControl(v4l2.CIDExposureAuto); ok {
			if dev.SetControl(v4l2.CIDExposureAuto, v4l2.ExposureAperturePriority) != nil {
				_ = dev.SetControl(v4l2.CIDExposureAuto, v4l2.ExposureAuto)
			}
		}
		if _, ok := dev.QueryControl(v4l2.CIDAutogain); ok {
			_ = dev.SetControl(v4l2.CIDAutogain, 1)
		}
	}
}

func (w *worker) applyControlsLive() {
	w.mu.Lock()
	dev := w.dev
	if dev != nil {
		w.applyControls(dev, w.settings())
	}
	w.mu.Unlock()
	w.resetDetect.Store(true)
}

// loop reads frames, throttles them to the configured rate and processes them.
// read must call want for every frame the camera delivers and return
// (nil, nil) without further work when want returns false. Cameras often
// stream faster than requested (many cannot go below 5-30 fps), so surplus
// frames are dropped before they are copied or converted.
func (w *worker) loop(ctx context.Context, fps int, read func(want func() bool) ([]byte, error)) error {
	w.det.Reset()
	w.fullDecode = false
	w.warmupUntil = time.Now().Add(warmup)
	interval := time.Second / time.Duration(fps)
	var last time.Time
	want := func() bool {
		now := time.Now()
		if !last.IsZero() && now.Sub(last) < interval*9/10 {
			return false
		}
		last = now
		return true
	}
	misses := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-w.restart:
			return errRestart
		default:
		}
		data, err := read(want)
		if errors.Is(err, v4l2.ErrTimeout) {
			misses++
			if misses >= maxMisses {
				return fmt.Errorf("no frames for %d seconds", misses)
			}
			continue
		}
		if err != nil {
			return err
		}
		misses = 0
		if data == nil {
			continue // surplus frame, dropped
		}
		w.handle(Frame{Time: last, JPEG: data})
	}
}

func (w *worker) handle(f Frame) {
	w.latest.Store(&f)
	cs := w.settings()
	if cs.Paused {
		// Monitoring is off: keep the frame for the live view only. No
		// decoding, detection, pre-roll buffering or recording.
		if !w.paused {
			w.paused = true
			w.rec.close()
		}
		return
	}
	if w.paused {
		// Do not compare against a frame from before the pause.
		w.paused = false
		w.det.Reset()
		w.warmupUntil = f.Time.Add(controlSettle)
	}
	if w.resetDetect.Swap(false) {
		w.det.Reset()
		w.warmupUntil = f.Time.Add(controlSettle)
	}
	changed, analysed := 0, false
	w.updateMask(cs.Zones)
	// 10% tolerance: frames arrive with jitter, and a strict comparison would
	// skip every other frame when the analysis rate equals the frame rate.
	detectEvery := time.Second / time.Duration(cs.AnalysisFPS) * 9 / 10
	if f.Time.After(w.warmupUntil) && f.Time.Sub(w.lastDetect) >= detectEvery {
		w.lastDetect = f.Time
		img, err := w.analysisImage(f.JPEG)
		if err != nil {
			w.decodeErrs++
			if w.decodeErrs%100 == 1 {
				w.lg().Warn("cannot decode frame", "err", err, "count", w.decodeErrs)
			}
		} else {
			changed, analysed = w.det.Check(img, w.mask, cs.Sensitivity)
		}
	}
	percent := 0.0
	if analysed && w.maskArea > 0 {
		percent = float64(changed) * 100 / float64(w.maskArea)
	}
	isMotion := analysed && percent >= cs.MotionPercent
	if isMotion {
		w.lg().Debug("motion", "percent", fmt.Sprintf("%.1f", percent), "pixels", changed, "threshold", cs.MotionPercent)
	}
	w.rec.feed(f, isMotion, motionLevel{Pixels: changed, Percent: percent}, cs.Title)
}

// motionLevel is how much of the detection area changed.
type motionLevel struct {
	Pixels  int
	Percent float64
}

// updateMask rebuilds the detection mask when the zones change. The
// detector keeps whole frames, so no reset is needed.
func (w *worker) updateMask(zones []motion.Zone) {
	if w.maskArea > 0 && slices.Equal(zones, w.maskZones) {
		return
	}
	w.maskZones = slices.Clone(zones)
	w.mask = motion.NewMask(zones)
	w.maskArea = w.mask.Area()
}

// analysisImage returns the image used for motion detection. Normally only
// the DC coefficients of the luma blocks are decoded (a 1/8-scale image, 3-4
// times cheaper than a full decode). If the camera's JPEG variant is not
// supported, the session switches to full decoding for good: mixing the two
// methods between consecutive frames would show up as false motion.
func (w *worker) analysisImage(data []byte) (image.Image, error) {
	if !w.fullDecode {
		img, err := jpegx.LumaDC(data)
		if err == nil {
			return img, nil
		}
		if !errors.Is(err, jpegx.ErrUnsupported) {
			return nil, err
		}
		w.fullDecode = true
		w.det.Reset()
		w.lg().Info("fast motion analysis is not supported for this camera's JPEG format, using full decoding", "reason", err)
	}
	return jpeg.Decode(bytes.NewReader(data))
}
