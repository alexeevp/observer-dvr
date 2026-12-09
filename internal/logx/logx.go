// Package logx provides the application logger: slog output to stderr
// (collected by journald) plus an in-memory ring buffer for the web UI.
package logx

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// LevelAlert is a custom level for motion alerts, above ERROR.
const LevelAlert = slog.Level(12)

// LevelName returns the display name of a level.
func LevelName(l slog.Level) string {
	switch {
	case l >= LevelAlert:
		return "ALERT"
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARN"
	case l >= slog.LevelInfo:
		return "INFO"
	default:
		return "DEBUG"
	}
}

// ParseLevel converts a level name to a level (unknown names mean DEBUG).
func ParseLevel(s string) slog.Level {
	switch strings.ToUpper(s) {
	case "ALERT":
		return LevelAlert
	case "ERROR":
		return slog.LevelError
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "INFO":
		return slog.LevelInfo
	}
	return slog.LevelDebug
}

// Entry is one buffered log record.
type Entry struct {
	ID      int64     `json:"id"`
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	level   slog.Level
}

// Buffer keeps the most recent log entries.
type Buffer struct {
	mu      sync.Mutex
	entries []Entry
	size    int
	nextID  int64
}

// NewBuffer creates a ring buffer holding up to size entries.
func NewBuffer(size int) *Buffer {
	return &Buffer{size: size, nextID: 1}
}

func (b *Buffer) add(e Entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e.ID = b.nextID
	b.nextID++
	b.entries = append(b.entries, e)
	if len(b.entries) > b.size {
		// Drop the oldest quarter at once to avoid copying on every record.
		n := len(b.entries) - b.size*3/4
		b.entries = append(b.entries[:0], b.entries[n:]...)
	}
}

// Since returns entries with ID > after and level >= min, oldest first.
func (b *Buffer) Since(after int64, min slog.Level, limit int) []Entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []Entry{}
	for _, e := range b.entries {
		if e.ID > after && e.level >= min {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

type handler struct {
	buf    *Buffer
	out    slog.Handler
	min    slog.Level
	prefix string // formatted attrs added via WithAttrs
	group  string
}

// New creates a logger that writes to w and to buf.
func New(w io.Writer, buf *Buffer, min slog.Level, withTime bool) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: min,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 {
				if a.Key == slog.LevelKey {
					return slog.String(slog.LevelKey, LevelName(a.Value.Any().(slog.Level)))
				}
				if a.Key == slog.TimeKey && !withTime {
					return slog.Attr{}
				}
			}
			return a
		},
	}
	return slog.New(&handler{buf: buf, out: slog.NewTextHandler(w, opts), min: min})
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.min }

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	var sb strings.Builder
	sb.WriteString(r.Message)
	sb.WriteString(h.prefix)
	r.Attrs(func(a slog.Attr) bool {
		writeAttr(&sb, h.group, a)
		return true
	})
	h.buf.add(Entry{Time: r.Time, Level: LevelName(r.Level), Message: sb.String(), level: r.Level})
	return h.out.Handle(ctx, r)
}

func writeAttr(sb *strings.Builder, group string, a slog.Attr) {
	if a.Equal(slog.Attr{}) {
		return
	}
	key := a.Key
	if group != "" {
		key = group + "." + key
	}
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		for _, ga := range v.Group() {
			writeAttr(sb, key, ga)
		}
		return
	}
	s := v.String()
	if strings.ContainsAny(s, " \t\"=") {
		s = fmt.Sprintf("%q", s)
	}
	sb.WriteString(" ")
	sb.WriteString(key)
	sb.WriteString("=")
	sb.WriteString(s)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var sb strings.Builder
	sb.WriteString(h.prefix)
	for _, a := range attrs {
		writeAttr(&sb, h.group, a)
	}
	return &handler{buf: h.buf, out: h.out.WithAttrs(attrs), min: h.min, prefix: sb.String(), group: h.group}
}

func (h *handler) WithGroup(name string) slog.Handler {
	g := name
	if h.group != "" {
		g = h.group + "." + name
	}
	return &handler{buf: h.buf, out: h.out.WithGroup(name), min: h.min, prefix: h.prefix, group: g}
}
