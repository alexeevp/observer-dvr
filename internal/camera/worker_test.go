package camera

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
)

// A camera streaming at 30 fps with the frame rate set to 2 must deliver
// only about two frames per second for processing; the rest are dropped
// before any work is done on them.
func TestLoopDropsSurplusFrames(t *testing.T) {
	m := &Manager{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w := &worker{m: m, restart: make(chan struct{}, 1)}
	w.rec.w = w
	cs := config.DefaultCamera("test")
	cs.FPS = 2
	w.cfg.Store(&cs)

	ctx, cancel := context.WithTimeout(context.Background(), 1050*time.Millisecond)
	defer cancel()
	kept, total := 0, 0
	_ = w.loop(ctx, cs.FPS, func(want func() bool) ([]byte, error) {
		time.Sleep(33 * time.Millisecond)
		total++
		if !want() {
			return nil, nil
		}
		kept++
		return []byte{0xFF, 0xD8}, nil
	})
	if total < 25 {
		t.Fatalf("only %d frames read", total)
	}
	if kept < 2 || kept > 3 {
		t.Fatalf("kept %d of %d frames, want 2-3", kept, total)
	}
	if w.latest.Load() == nil {
		t.Fatal("kept frames were not processed")
	}
}

// While monitoring is paused frames are only stored for the live view:
// nothing is decoded, buffered for pre-roll or recorded.
func TestPausedSkipsAnalysis(t *testing.T) {
	m := &Manager{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w := &worker{m: m, restart: make(chan struct{}, 1)}
	w.rec.w = w
	cs := config.DefaultCamera("test")
	cs.Paused = true
	w.cfg.Store(&cs)

	start := time.Now()
	for i := 0; i < 10; i++ {
		w.handle(Frame{Time: start.Add(time.Duration(i) * time.Second), JPEG: []byte{0xFF, 0xD8}})
	}
	if !w.lastDetect.IsZero() || w.decodeErrs != 0 {
		t.Fatal("frames were analysed while paused")
	}
	if len(w.rec.ring) != 0 {
		t.Fatal("pre-roll buffer filled while paused")
	}
	if w.latest.Load() == nil {
		t.Fatal("live frame not stored while paused")
	}

	cs.Paused = false
	w.cfg.Store(&cs)
	resume := start.Add(20 * time.Second)
	w.handle(Frame{Time: resume, JPEG: []byte{0xFF, 0xD8}})
	if w.paused || !w.warmupUntil.After(resume) {
		t.Fatal("detector was not reset with a settle delay after resuming")
	}
}

// Detection and alerts are switched separately; turning detection off keeps
// the alerts setting, so it comes back when detection is turned on again.
func TestSetMonitoring(t *testing.T) {
	store, err := config.Load(t.TempDir() + "/config.json")
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: store, log: slog.New(slog.NewTextHandler(io.Discard, nil)), workers: map[string]*worker{}}
	w := &worker{m: m, id: "cam1", key: "key1", restart: make(chan struct{}, 1)}
	cs := store.Camera("key1", "test")
	w.cfg.Store(&cs)
	m.workers["key1"] = w

	on, off := true, false
	steps := []struct {
		detect, notify      *bool
		wantPaused, wantMut bool
	}{
		{nil, &off, false, true},
		{&off, nil, true, true},
		{nil, &on, true, false}, // alerts setting changes while detection is off
		{&on, nil, false, false},
	}
	for i, st := range steps {
		info, err := m.SetMonitoring("cam1", nil, st.detect, st.notify)
		if err != nil {
			t.Fatal(err)
		}
		saved := store.Get().Cameras["key1"]
		if info.Settings.Paused != st.wantPaused || info.Settings.Muted != st.wantMut ||
			saved.Paused != st.wantPaused || saved.Muted != st.wantMut {
			t.Fatalf("step %d: got paused=%v muted=%v, saved paused=%v muted=%v", i,
				info.Settings.Paused, info.Settings.Muted, saved.Paused, saved.Muted)
		}
	}
}

// A temporary mute from the messenger buttons survives a settings save from
// the UI and ends when alerts are turned on explicitly.
func TestMuteFor(t *testing.T) {
	store, err := config.Load(t.TempDir() + "/config.json")
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: store, log: slog.New(slog.NewTextHandler(io.Discard, nil)), workers: map[string]*worker{}}
	w := &worker{m: m, id: "cam1", key: "key1", restart: make(chan struct{}, 1)}
	cs := store.Camera("key1", "test")
	w.cfg.Store(&cs)
	m.workers["key1"] = w

	if _, _, err := m.MuteFor("nope", time.Hour); err != ErrNotFound {
		t.Fatalf("unknown camera: err = %v", err)
	}
	title, until, err := m.MuteFor("cam1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if title != "test" || until.Before(time.Now().Add(59*time.Minute)) {
		t.Fatalf("got %q until %v", title, until)
	}
	now := time.Now()
	if !w.settings().AlertsMuted(now) || w.settings().AlertsMuted(until.Add(time.Second)) {
		t.Fatal("mute window is wrong")
	}
	if store.Get().Cameras["key1"].MutedUntil != until.UnixMilli() {
		t.Fatal("mute was not saved")
	}

	s := w.settings()
	s.MutedUntil = 0 // the UI does not send it
	if _, err := m.Update("cam1", s); err != nil {
		t.Fatal(err)
	}
	if !w.settings().AlertsMuted(now) {
		t.Fatal("settings save ended the temporary mute")
	}

	on := true
	if _, err := m.SetMonitoring("cam1", nil, nil, &on); err != nil {
		t.Fatal(err)
	}
	if w.settings().AlertsMuted(now) || store.Get().Cameras["key1"].MutedUntil != 0 {
		t.Fatal("turning alerts on did not end the temporary mute")
	}
}

// A camera turned off is not polled. Turned on, it connects at once and a
// failing camera is retried after 1, 2, 4... seconds, not at a fixed rate.
// Saving other settings does not change whether the camera is on.
func TestEnabledAndBackoff(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(rw, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	store, err := config.Load(t.TempDir() + "/config.json")
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: store, log: slog.New(slog.NewTextHandler(io.Discard, nil)), workers: map[string]*worker{}}
	w := &worker{m: m, id: "cam1", key: "key1", network: true, restart: make(chan struct{}, 1)}
	w.rec.w = w
	cs := store.Camera("key1", "phone")
	cs.Enabled, cs.URL = false, srv.URL
	if err := store.Update(func(c *config.Config) { cp := cs; c.Cameras["key1"] = &cp }); err != nil {
		t.Fatal(err)
	}
	w.cfg.Store(&cs)
	m.workers["key1"] = w

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	time.Sleep(300 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("camera turned off was polled %d times", n)
	}

	on := true
	info, err := m.SetMonitoring("cam1", &on, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Settings.Enabled || !store.Get().Cameras["key1"].Enabled {
		t.Fatal("camera was not turned on")
	}
	s := w.settings()
	s.Enabled = false // the settings form does not send it
	if _, err := m.Update("cam1", s); err != nil {
		t.Fatal(err)
	}
	if !w.settings().Enabled {
		t.Fatal("settings save turned the camera off")
	}

	// Update did not ask for a restart (only the stream settings do), so
	// attempts come at about 0, 1 and 3 seconds after turning on.
	time.Sleep(3500 * time.Millisecond)
	if n := hits.Load(); n != 3 {
		t.Fatalf("got %d attempts in 3.5 s, want 3 (1 s, then 2 s apart)", n)
	}
	if info := w.info(); info.Online || info.Error == "" {
		t.Fatalf("failing camera: online=%v error=%q", info.Online, info.Error)
	}

	off := false
	if _, err := m.SetMonitoring("cam1", &off, nil, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	before := hits.Load()
	time.Sleep(time.Second)
	if hits.Load() != before {
		t.Fatal("camera turned off is still polled")
	}
	if info := w.info(); info.Error != "" {
		t.Fatalf("camera turned off keeps error %q", info.Error)
	}
}
