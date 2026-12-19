package camera

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
	"github.com/alexeevp/observer-dvr/internal/records"
)

// A pause shorter than quietLimit stays inside one record. The quiet tail is
// cut to postRoll, and the cut frames still serve as pre-roll of the next
// incident.
func TestRecorderPausesAndTail(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg, err := config.Load(t.TempDir() + "/config.json")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := records.Open(t.TempDir(), log)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: cfg, recs: recs, log: log}
	w := &worker{m: m, id: "cam1", key: "key1"}
	w.rec.w = w
	cs := config.DefaultCamera("test")
	cs.Muted = true
	w.cfg.Store(&cs)

	base := time.Now().Truncate(time.Second)
	motion := map[int]bool{10: true, 35: true, 66: true}
	for s := 0; s <= 70; s++ { // one frame per second
		w.rec.feed(Frame{Time: base.Add(time.Duration(s) * time.Second), JPEG: []byte{1, 2, 3}},
			motion[s], motionLevel{}, "test")
		if s == 60 { // 25 seconds into the pause: the tail is not listed yet
			_, frames, err := recs.Get(recs.List("", 0, 0, 1)[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if last := base.Add(40 * time.Second).UnixMilli(); len(frames) != 33 || frames[32] != last {
				t.Fatalf("record in progress lists %d frames, want 33 up to second 40", len(frames))
			}
		}
	}
	w.rec.close() // the camera stops 4 seconds after the last motion

	list := recs.List("", 0, 0, 0) // newest first
	if len(list) != 2 {
		t.Fatalf("got %d records, want 2", len(list))
	}
	for i, want := range []struct{ from, to int }{{64, 70}, {8, 40}} {
		meta, frames, err := recs.Get(list[i].ID)
		if err != nil {
			t.Fatal(err)
		}
		n := want.to - want.from + 1
		from := base.Add(time.Duration(want.from) * time.Second).UnixMilli()
		to := base.Add(time.Duration(want.to) * time.Second).UnixMilli()
		if meta.Start != from || meta.End != to || meta.Frames != n || len(frames) != n || meta.Bytes != int64(3*n) || !meta.Done {
			t.Fatalf("record %d: %+v with %d files, want seconds %d-%d", i, meta, len(frames), want.from, want.to)
		}
	}
}
