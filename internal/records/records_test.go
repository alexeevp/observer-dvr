package records

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreLifecycle(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := Open(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 6, 14, 5, 7, 0, time.Local)
	w, err := s.Begin(Meta{CameraID: "abc123", Camera: "Hall"}, start)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := w.Add(start.Add(time.Duration(i)*500*time.Millisecond), []byte("jpegdata")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete(w.ID()); err == nil {
		t.Fatal("in-progress record must not be deletable")
	}

	// Simulate a crash: reopen without Close.
	s2, err := Open(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	m, frames, err := s2.Get(w.ID())
	if err != nil || !m.Done || m.Frames != 5 || len(frames) != 5 || m.End-m.Start != 2000 {
		t.Fatalf("recovered meta=%+v frames=%d err=%v", m, len(frames), err)
	}

	// Retention by size removes the oldest finished record.
	w2, _ := s2.Begin(Meta{CameraID: "abc123"}, start.Add(time.Hour))
	_ = w2.Add(start.Add(time.Hour), []byte("x"))
	_ = w2.Close()
	s2.Enforce(10, 0, 0)
	if got := s2.List("", 0, 0, 0); len(got) != 1 || got[0].ID != w2.ID() {
		t.Fatalf("after retention: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, w.ID())); !os.IsNotExist(err) {
		t.Fatal("old record directory still exists")
	}
	if _, err := s2.FramePath("../etc", "0000000000001.jpg"); err == nil {
		t.Fatal("path traversal accepted")
	}
}

func TestEnforceKeepsRecordsWhenDiskIsFullOfOtherData(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := Open(t.TempDir(), log)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 6, 14, 5, 7, 0, time.Local)
	for i := 0; i < 3; i++ {
		w, err := s.Begin(Meta{CameraID: "abc123"}, start.Add(time.Duration(i)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		_ = w.Add(start.Add(time.Duration(i)*time.Hour), []byte("jpegdata"))
		_ = w.Close()
	}
	// Deleting every record cannot free this much, so none may be deleted.
	s.Enforce(1<<40, 0, 1<<62)
	if got := s.List("", 0, 0, 0); len(got) != 3 {
		t.Fatalf("records deleted for a disk shortage they cannot fix: %d left", len(got))
	}
}
