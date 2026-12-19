package camera

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"time"

	"github.com/alexeevp/observer-dvr/internal/jpegx"
	"github.com/alexeevp/observer-dvr/internal/notify"
	"github.com/alexeevp/observer-dvr/internal/records"
)

const (
	preRoll     = 2 * time.Second  // frames kept before the alert
	quietLimit  = 30 * time.Second // an incident ends after this long without motion
	postRoll    = 5 * time.Second  // frames kept after the last motion of an incident
	maxIncident = 10 * time.Minute // long incidents are split
)

// recorder keeps a pre-roll ring buffer and writes incidents.
//
// Frames are written to disk during the whole quietLimit wait. If motion
// resumes, the pause stays in the record; if not, the tail after postRoll is
// deleted when the incident is closed.
type recorder struct {
	w          *worker
	ring       []Frame
	out        *records.Writer
	start      time.Time
	lastMotion time.Time
	lastAlert  time.Time
	writeErr   bool
}

func (r *recorder) feed(f Frame, isMotion bool, changed motionLevel, title string) {
	r.ring = append(r.ring, f)
	cut := 0
	for cut < len(r.ring) && f.Time.Sub(r.ring[cut].Time) > preRoll {
		cut++
	}
	if cut > 0 {
		r.ring = append(r.ring[:0], r.ring[cut:]...)
	}
	if r.out == nil {
		if isMotion {
			r.begin(f, changed, title)
		}
		return
	}
	if err := r.out.Add(f.Time, f.JPEG); err != nil && !r.writeErr {
		r.writeErr = true
		r.w.lg().Error("cannot write frame", "err", err)
	}
	if isMotion {
		r.lastMotion = f.Time
		r.out.Keep(f.Time.Add(postRoll))
		r.out.Update(func(m *records.Meta) {
			if changed.Percent > m.PeakPercent {
				m.PeakPercent = changed.Percent
				m.PeakPixels = changed.Pixels
			}
		})
	}
	if f.Time.Sub(r.lastMotion) >= quietLimit || f.Time.Sub(r.start) >= maxIncident {
		// Frames trimmed from this record are the pre-roll of the next one.
		ring, end := r.ring, r.lastMotion.Add(postRoll)
		r.close()
		for _, rf := range ring {
			if rf.Time.After(end) {
				r.ring = append(r.ring, rf)
			}
		}
	}
}

func (r *recorder) begin(f Frame, changed motionLevel, title string) {
	w := r.w
	out, err := w.m.recs.Begin(records.Meta{
		CameraKey:   w.key,
		CameraID:    w.id,
		Camera:      title,
		AlertAt:     f.Time.UnixMilli(),
		PeakPixels:  changed.Pixels,
		PeakPercent: changed.Percent,
	}, f.Time)
	if err != nil {
		w.lg().Error("cannot start recording", "err", err)
		return
	}
	r.out = out
	out.Keep(f.Time.Add(postRoll))
	r.writeErr = false
	w.recording.Store(true)
	for _, rf := range r.ring {
		if err := out.Add(rf.Time, rf.JPEG); err != nil && !r.writeErr {
			r.writeErr = true
			w.lg().Error("cannot write frame", "err", err)
		}
	}
	r.ring = r.ring[:0]
	// Full decode once per incident for the preview shown in Records.
	if img, err := jpeg.Decode(bytes.NewReader(f.JPEG)); err == nil {
		if th, err := jpegx.Thumbnail(img, 320, 240); err == nil {
			_ = out.SetThumb(th)
		}
	}
	r.start, r.lastMotion = f.Time, f.Time

	cooldown := time.Duration(w.m.cfg.Get().AlertCooldownSec) * time.Second
	if s := w.settings(); s.AlertsMuted(f.Time) {
		w.lg().Info("motion detected, alerts are off for this camera", "percent", fmt.Sprintf("%.1f", changed.Percent))
	} else if r.lastAlert.IsZero() || f.Time.Sub(r.lastAlert) >= cooldown {
		r.lastAlert = f.Time
		out.Update(func(m *records.Meta) { m.Alerted = true })
		w.m.notify.Send(notify.Alert{
			Time:     f.Time,
			Camera:   title,
			CameraID: w.id,
			Text: fmt.Sprintf("Motion detected: %s at %s (%.1f%% of the detection area changed)",
				title, f.Time.Format("2006-01-02 15:04:05"), changed.Percent),
			Image: f.JPEG,
		})
	} else {
		w.lg().Info("motion detected, alert suppressed by cooldown", "percent", fmt.Sprintf("%.1f", changed.Percent))
	}
	w.lg().Info("recording started", "record", out.ID())
}

func (r *recorder) close() {
	r.ring = r.ring[:0]
	if r.out == nil {
		return
	}
	id := r.out.ID()
	if err := r.out.Trim(); err != nil {
		r.w.lg().Warn("cannot trim recording", "record", id, "err", err)
	}
	var length time.Duration
	r.out.Update(func(m *records.Meta) { length = time.Duration(m.End-m.Start) * time.Millisecond })
	if err := r.out.Close(); err != nil {
		r.w.lg().Error("cannot finish recording", "record", id, "err", err)
	} else {
		r.w.lg().Info("recording finished", "record", id, "duration", length.Round(time.Second).String())
	}
	r.out = nil
	r.w.recording.Store(false)
	r.w.m.kickRetention()
}
