package camera

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alexeevp/observer-dvr/internal/jpegx"
	"github.com/alexeevp/observer-dvr/internal/v4l2"
)

// streamIdle is how long a network camera may send nothing before the
// connection is dropped and opened again.
const streamIdle = maxMisses * time.Second

// streamClient opens network camera streams. It has no overall timeout,
// since a stream never ends; a stalled stream is detected by httpSession.
// Cameras are usually on the local network, so proxy settings from the
// environment are not used.
var streamClient = &http.Client{
	Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		DisableCompression:    true,
	},
}

// errStalled is returned when a network camera stops sending data.
var errStalled = fmt.Errorf("no data from the camera for %d seconds", maxMisses)

// httpSession captures an MJPEG stream over HTTP, such as the /video stream
// of the IP Webcam app on Android or the MJPEG stream of an IP camera.
// Frames are JPEG already, so they go to detection and recording as they
// are. Frames above the configured rate are skipped without being copied.
func (w *worker) httpSession(ctx context.Context) error {
	cs := w.settings()
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(sctx, http.MethodGet, cs.URL, nil)
	if err != nil {
		return err
	}
	if cs.User != "" || cs.Password != "" {
		req.SetBasicAuth(cs.User, cs.Password)
	}
	req.Header.Set("User-Agent", "observer-dvr")
	resp, err := streamClient.Do(req)
	if err != nil {
		return fmt.Errorf("cannot connect: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		if strings.HasPrefix(strings.ToLower(resp.Header.Get("WWW-Authenticate")), "digest") {
			return errors.New("the camera requires Digest authentication, only Basic is supported")
		}
		return errors.New("access denied: check the user and password")
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("the camera answered %s", resp.Status)
	}
	ct := resp.Header.Get("Content-Type")
	mt, params, _ := mime.ParseMediaType(ct)
	switch {
	case strings.HasPrefix(mt, "multipart/"):
	case strings.HasPrefix(mt, "image/"):
		return errors.New("the URL returns a single picture, not a video stream: use the MJPEG stream URL (for IP Webcam it ends with /video)")
	default:
		return fmt.Errorf("the URL is not an MJPEG stream (Content-Type %q)", ct)
	}

	// Drop the connection when nothing arrives for a while: a camera that
	// went away (Wi-Fi lost, phone asleep) often leaves the TCP connection
	// open, and a read would wait forever.
	var stalled atomic.Bool
	idle := time.AfterFunc(streamIdle, func() { stalled.Store(true); cancel() })
	defer idle.Stop()

	mr := newMJPEGReader(resp.Body, params["boundary"])
	read := func(want func() bool) ([]byte, error) {
		data, err := mr.next(want)
		if err != nil {
			if stalled.Load() {
				return nil, errStalled
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		idle.Reset(streamIdle)
		return data, nil
	}

	// The first frame gives the resolution, which is set on the phone or
	// camera, not here.
	var first []byte
	for first == nil {
		if first, err = read(func() bool { return true }); err != nil {
			return err
		}
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(first))
	if err != nil {
		return fmt.Errorf("the stream does not contain JPEG frames: %w", err)
	}
	size := v4l2.Size{Width: cfg.Width, Height: cfg.Height}
	w.mu.Lock()
	w.format = "MJPEG"
	w.size = size
	w.sizes = []v4l2.Size{size}
	w.hasBrightness = false
	w.mu.Unlock()
	w.setOnline()
	w.lg().Info("capture started", "url", cs.URL, "size", size.String(), "fps", cs.FPS)

	return w.loop(ctx, cs.FPS, func(want func() bool) ([]byte, error) {
		data, err := read(want)
		if err != nil || data == nil {
			return nil, err
		}
		w.checkSize(data)
		return jpegx.FixMJPEG(data), nil
	})
}

// checkSize follows resolution changes made on the camera while streaming.
// Detection restarts, since frames of different sizes cannot be compared.
func (w *worker) checkSize(data []byte) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return
	}
	size := v4l2.Size{Width: cfg.Width, Height: cfg.Height}
	w.mu.Lock()
	changed := size != w.size
	if changed {
		w.size = size
		w.sizes = []v4l2.Size{size}
	}
	w.mu.Unlock()
	if changed {
		w.resetDetect.Store(true)
		w.lg().Info("camera resolution changed", "size", size.String())
	}
}

// unwrapURLError drops the method and URL that net/http adds to errors: the
// URL is already in the log, and the bare cause reads better in the UI.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
