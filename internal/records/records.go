// Package records stores motion incidents on disk.
//
// Layout: <dir>/<id>/meta.json, <dir>/<id>/thumb.jpg and one JPEG per frame
// named by its Unix time in milliseconds (0001733490000123.jpg). Frames are
// written as they arrive, so a crash loses at most the frame being written;
// unfinished incidents are recovered on startup.
package records

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Meta describes one incident.
type Meta struct {
	ID         string `json:"id"`
	CameraKey  string `json:"cameraKey"`
	CameraID   string `json:"cameraId"`
	Camera     string `json:"camera"` // camera title at recording time
	Start      int64  `json:"start"`  // first frame, Unix ms
	End        int64  `json:"end"`    // last frame, Unix ms
	AlertAt    int64  `json:"alertAt"`
	Alerted    bool   `json:"alerted"` // a notification was sent (not suppressed by cooldown)
	Frames     int    `json:"frames"`
	Bytes      int64  `json:"bytes"`
	PeakPixels int    `json:"peakPixels"`
	// Peak changed share of the detection area, percent.
	PeakPercent float64 `json:"peakPercent,omitempty"`
	Done        bool    `json:"done"`

	// Frames after this time (Unix ms, 0 = none) are deleted when the incident
	// ends, unless motion resumes. Set only while recording.
	keepUntil int64
}

var (
	idRe    = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[a-z0-9]{1,16}(-[0-9]+)?$`)
	frameRe = regexp.MustCompile(`^[0-9]{13,16}\.jpg$`)
)

// ValidID reports whether s is a well-formed record id.
func ValidID(s string) bool { return idRe.MatchString(s) }

// Store is the on-disk incident collection with an in-memory index.
type Store struct {
	dir   string
	log   *slog.Logger
	mu    sync.Mutex
	items map[string]*Meta

	diskWarnAt time.Time // last low-disk warning; used only by Enforce
}

// Open loads (and repairs) all incidents under dir.
func Open(dir string, log *slog.Logger) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, log: log, items: map[string]*Meta{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		m, err := s.load(e.Name())
		if err != nil {
			log.Warn("removing broken record", "id", e.Name(), "err", err)
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
			continue
		}
		s.items[m.ID] = m
	}
	log.Info("records loaded", "count", len(s.items), "dir", dir)
	return s, nil
}

func (s *Store) load(id string) (*Meta, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, id, "meta.json"))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	m.ID = id
	if !m.Done {
		// Interrupted by a crash or power loss: rebuild from the frames on disk.
		frames, size := s.scanFrames(id)
		if len(frames) == 0 {
			return nil, errors.New("no frames")
		}
		m.Frames, m.Bytes = len(frames), size
		m.Start, m.End = frames[0], frames[len(frames)-1]
		m.Done = true
		_ = writeMeta(filepath.Join(s.dir, id), &m)
	}
	return &m, nil
}

func (s *Store) scanFrames(id string) ([]int64, int64) {
	entries, _ := os.ReadDir(filepath.Join(s.dir, id))
	var out []int64
	var size int64
	for _, e := range entries {
		if !frameRe.MatchString(e.Name()) {
			continue
		}
		ms, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), ".jpg"), 10, 64)
		if err != nil {
			continue
		}
		out = append(out, ms)
		if info, err := e.Info(); err == nil {
			size += info.Size()
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, size
}

func writeMeta(dir string, m *Meta) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "meta.json.tmp")
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "meta.json"))
}

// List returns incidents newest first. cameraID filters by camera when set;
// from/to (Unix ms, 0 = unbounded) filter by start time; limit caps the result.
func (s *Store) List(cameraID string, from, to int64, limit int) []Meta {
	s.mu.Lock()
	out := make([]Meta, 0, len(s.items))
	for _, m := range s.items {
		if cameraID != "" && m.CameraID != cameraID {
			continue
		}
		if (from > 0 && m.Start < from) || (to > 0 && m.Start >= to) {
			continue
		}
		out = append(out, *m)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Start > out[j].Start })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Get returns an incident and its frame timestamps. For an incident still
// being recorded, frames that may yet be trimmed are left out: a player that
// got them would be left with a tail of deleted frames.
func (s *Store) Get(id string) (Meta, []int64, error) {
	s.mu.Lock()
	m, ok := s.items[id]
	var cp Meta
	if ok {
		cp = *m
	}
	s.mu.Unlock()
	if !ok {
		return Meta{}, nil, os.ErrNotExist
	}
	frames, _ := s.scanFrames(id)
	if !cp.Done && cp.keepUntil > 0 {
		n := sort.Search(len(frames), func(i int) bool { return frames[i] > cp.keepUntil })
		frames = frames[:n]
		cp.End = min(cp.End, cp.keepUntil)
	}
	return cp, frames, nil
}

// FrameName returns the file name of the frame captured at ms (Unix ms).
func FrameName(ms int64) string { return fmt.Sprintf("%013d.jpg", ms) }

// FramePath returns the file of a frame, validating the names.
func (s *Store) FramePath(id, name string) (string, error) {
	if !ValidID(id) || !frameRe.MatchString(name) {
		return "", os.ErrNotExist
	}
	return filepath.Join(s.dir, id, name), nil
}

// ThumbPath returns the thumbnail file of an incident.
func (s *Store) ThumbPath(id string) (string, error) {
	if !ValidID(id) {
		return "", os.ErrNotExist
	}
	return filepath.Join(s.dir, id, "thumb.jpg"), nil
}

// Delete removes an incident. Incidents still being recorded cannot be deleted.
func (s *Store) Delete(id string) error {
	if !ValidID(id) {
		return os.ErrNotExist
	}
	s.mu.Lock()
	m, ok := s.items[id]
	if ok && !m.Done {
		s.mu.Unlock()
		return errors.New("record is still in progress")
	}
	delete(s.items, id)
	s.mu.Unlock()
	if !ok {
		return os.ErrNotExist
	}
	return os.RemoveAll(filepath.Join(s.dir, id))
}

// Usage returns the number of incidents and their total size in bytes.
func (s *Store) Usage() (count int, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.items {
		bytes += m.Bytes
	}
	return len(s.items), bytes
}

// FreeBytes returns the free space on the records file system.
func (s *Store) FreeBytes() (free, total int64) {
	var st unix.Statfs_t
	if err := unix.Statfs(s.dir, &st); err != nil {
		return -1, -1
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize)
}

// Enforce deletes the oldest finished incidents until the total size is under
// maxBytes, nothing is older than keepDays (0 disables) and at least minFree
// bytes are free on disk. Records are deleted for disk space only when that
// actually frees enough: if other data filled the disk, wiping the archive
// would not help, so the records are kept and a warning is logged instead.
func (s *Store) Enforce(maxBytes int64, keepDays int, minFree int64) {
	cutoff := int64(0)
	if keepDays > 0 {
		cutoff = time.Now().AddDate(0, 0, -keepDays).UnixMilli()
	}
	all := s.List("", 0, 0, 0) // newest first
	_, total := s.Usage()
	free, _ := s.FreeBytes()
	var finished int64
	for _, m := range all {
		if m.Done {
			finished += m.Bytes
		}
	}
	diskCleanup := free >= 0 && free < minFree
	if diskCleanup && minFree-free > finished {
		diskCleanup = false
		if time.Since(s.diskWarnAt) >= time.Hour {
			s.diskWarnAt = time.Now()
			s.log.Warn("retention: disk is almost full with other data, records are kept",
				"free", free, "records", finished)
		}
	}
	removed := 0
	for i := len(all) - 1; i >= 0; i-- {
		m := all[i]
		if !m.Done {
			continue
		}
		tooOld := cutoff > 0 && m.End < cutoff
		tooBig := total > maxBytes
		lowDisk := diskCleanup && free < minFree
		if !tooOld && !tooBig && !lowDisk {
			break
		}
		if err := s.Delete(m.ID); err != nil {
			s.log.Warn("retention: delete failed", "id", m.ID, "err", err)
			continue
		}
		total -= m.Bytes
		if free >= 0 {
			free += m.Bytes
		}
		removed++
	}
	if removed > 0 {
		s.log.Info("retention: old records removed", "count", removed)
	}
}

// Writer records one incident.
type Writer struct {
	s    *Store
	dir  string
	meta *Meta
}

// Begin creates a new incident. m.ID is derived from start time and camera.
func (s *Store) Begin(m Meta, start time.Time) (*Writer, error) {
	base := fmt.Sprintf("%s-%s", start.Format("20060102-150405"), m.CameraID)
	id := base
	for i := 2; ; i++ {
		if _, err := os.Stat(filepath.Join(s.dir, id)); errors.Is(err, os.ErrNotExist) {
			break
		}
		id = fmt.Sprintf("%s-%d", base, i)
	}
	dir := filepath.Join(s.dir, id)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	m.ID = id
	m.Done = false
	if err := writeMeta(dir, &m); err != nil {
		return nil, err
	}
	mp := &m
	s.mu.Lock()
	s.items[id] = mp
	s.mu.Unlock()
	return &Writer{s: s, dir: dir, meta: mp}, nil
}

// ID returns the incident id.
func (w *Writer) ID() string { return w.meta.ID }

// Add writes one frame.
func (w *Writer) Add(t time.Time, jpeg []byte) error {
	ms := t.UnixMilli()
	if err := os.WriteFile(filepath.Join(w.dir, FrameName(ms)), jpeg, 0o640); err != nil {
		return err
	}
	w.s.mu.Lock()
	if w.meta.Frames == 0 || ms < w.meta.Start {
		w.meta.Start = ms
	}
	if ms > w.meta.End {
		w.meta.End = ms
	}
	w.meta.Frames++
	w.meta.Bytes += int64(len(jpeg))
	w.s.mu.Unlock()
	return nil
}

// Keep marks the frames captured up to end as staying in the incident.
func (w *Writer) Keep(end time.Time) {
	w.s.mu.Lock()
	w.meta.keepUntil = end.UnixMilli()
	w.s.mu.Unlock()
}

// Trim deletes the frames captured after the time set by Keep.
func (w *Writer) Trim() error {
	w.s.mu.Lock()
	last := w.meta.keepUntil
	done := last == 0 || w.meta.End <= last
	w.s.mu.Unlock()
	if done {
		return nil
	}
	frames, _ := w.s.scanFrames(w.meta.ID)
	var firstErr error
	for _, ms := range frames {
		if ms <= last {
			continue
		}
		if err := os.Remove(filepath.Join(w.dir, FrameName(ms))); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	// Recount from disk, so that the metadata is right even after an error.
	frames, size := w.s.scanFrames(w.meta.ID)
	w.s.mu.Lock()
	w.meta.Frames, w.meta.Bytes = len(frames), size
	if len(frames) > 0 {
		w.meta.Start, w.meta.End = frames[0], frames[len(frames)-1]
	}
	w.s.mu.Unlock()
	return firstErr
}

// SetThumb writes the preview image.
func (w *Writer) SetThumb(jpeg []byte) error {
	return os.WriteFile(filepath.Join(w.dir, "thumb.jpg"), jpeg, 0o640)
}

// Update changes metadata fields under the store lock.
func (w *Writer) Update(fn func(m *Meta)) {
	w.s.mu.Lock()
	fn(w.meta)
	w.s.mu.Unlock()
}

// Close finishes the incident.
func (w *Writer) Close() error {
	w.s.mu.Lock()
	w.meta.Done = true
	cp := *w.meta
	w.s.mu.Unlock()
	return writeMeta(w.dir, &cp)
}
