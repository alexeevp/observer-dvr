package camera

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"observer/internal/config"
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
