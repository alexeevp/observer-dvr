package notify

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
)

func TestTelegramSameChat(t *testing.T) {
	cases := []struct {
		cfg  string
		id   int64
		user string
		want bool
	}{
		{"-100123", -100123, "", true},
		{"-100123", -100124, "", false},
		{"@MyChannel", -1, "mychannel", true},
		{"@MyChannel", -1, "", false},
		{"@MyChannel", -1, "other", false},
	}
	for _, c := range cases {
		if got := telegramSameChat(c.cfg, c.id, c.user); got != c.want {
			t.Errorf("telegramSameChat(%q, %d, %q) = %v", c.cfg, c.id, c.user, got)
		}
	}
}

func TestTelegramButtons(t *testing.T) {
	n := New(func() config.Config { return config.Config{} }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if n.telegramButtons(Alert{CameraID: "cam1"}) != "" {
		t.Fatal("buttons without a mute handler")
	}
	n.SetMuteHandler(func(string, time.Duration) (string, time.Time, error) { return "", time.Time{}, nil })
	if n.telegramButtons(Alert{}) != "" {
		t.Fatal("buttons on a non-camera alert")
	}
	var kb struct {
		Rows [][]struct {
			Text string `json:"text"`
			Data string `json:"callback_data"`
		} `json:"inline_keyboard"`
	}
	if err := json.Unmarshal([]byte(n.telegramButtons(Alert{CameraID: "cam1"})), &kb); err != nil {
		t.Fatal(err)
	}
	if len(kb.Rows) != 1 || len(kb.Rows[0]) != 2 || kb.Rows[0][0].Data != "mute:cam1:1h" || kb.Rows[0][1].Data != "mute:cam1:8h" {
		t.Fatalf("keyboard = %+v", kb)
	}
	for _, b := range kb.Rows[0] {
		if len(b.Data) > 64 {
			t.Fatalf("callback data %q is over Telegram's 64-byte limit", b.Data)
		}
	}
}

// fakeMatrix is a minimal homeserver: it records sent events and serves a
// queued reaction on the second /sync.
type fakeMatrix struct {
	mu     sync.Mutex
	events []matrixEvent // sent by the client, with their room event type
	syncs  int
	react  []matrixEvent // returned by the next incremental sync
}

func (f *fakeMatrix) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	switch {
	case strings.HasSuffix(p, "/login"):
		_, _ = io.WriteString(w, `{"access_token":"tok","user_id":"@bot:hs"}`)
	case strings.Contains(p, "/join/"):
		_, _ = io.WriteString(w, `{"room_id":"!room:hs"}`)
	case strings.Contains(p, "/send/"):
		parts := strings.Split(p, "/")
		var c map[string]any
		_ = json.NewDecoder(r.Body).Decode(&c)
		id := "$e" + string(rune('a'+len(f.events)))
		f.events = append(f.events, matrixEvent{Type: parts[len(parts)-2], EventID: id, Content: c, Sender: "@bot:hs"})
		_ = json.NewEncoder(w).Encode(map[string]string{"event_id": id})
	case strings.Contains(p, "/event/"):
		id := p[strings.LastIndex(p, "/")+1:]
		for _, e := range f.events {
			if e.EventID == id {
				_ = json.NewEncoder(w).Encode(e)
				return
			}
		}
		http.Error(w, `{"errcode":"M_NOT_FOUND"}`, http.StatusNotFound)
	case strings.HasSuffix(p, "/sync"):
		f.syncs++
		var evs []matrixEvent
		if r.URL.Query().Get("since") != "" {
			evs, f.react = f.react, nil
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"next_batch": "b" + string(rune('0'+f.syncs)),
			"rooms": map[string]any{"join": map[string]any{
				"!room:hs": map[string]any{"timeline": map[string]any{"events": evs}},
			}},
		})
	default:
		http.NotFound(w, r)
	}
}

func reaction(sender, target, key string) matrixEvent {
	return matrixEvent{Type: "m.reaction", Sender: sender, EventID: "$r", Content: map[string]any{
		"m.relates_to": map[string]any{"rel_type": "m.annotation", "event_id": target, "key": key},
	}}
}

func TestMatrixMuteReactions(t *testing.T) {
	fm := &fakeMatrix{}
	srv := httptest.NewServer(fm)
	defer srv.Close()
	m := config.Matrix{Homeserver: srv.URL, User: "bot", Password: "pw", RoomID: "#room:hs"}
	n := New(func() config.Config { return config.Config{Matrix: m} }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	type call struct {
		id string
		d  time.Duration
	}
	var muted []call
	n.SetMuteHandler(func(id string, d time.Duration) (string, time.Time, error) {
		muted = append(muted, call{id, d})
		return "Kitchen", time.Now().Add(d), nil
	})
	ctx := context.Background()

	if err := n.deliver(ctx, Alert{Time: time.Now(), Camera: "Kitchen", CameraID: "cam1", Text: "Motion"}); err != nil {
		t.Fatal(err)
	}
	if len(fm.events) != 3 {
		t.Fatalf("sent %d events, want text + 2 reactions", len(fm.events))
	}
	alert := fm.events[0]
	if alert.Content[matrixCameraField] != "cam1" || !strings.Contains(alert.Content["body"].(string), "🔕") {
		t.Fatalf("alert content = %v", alert.Content)
	}
	for i, o := range muteOptions {
		rel := fm.events[1+i].Content["m.relates_to"].(map[string]any)
		if fm.events[1+i].Type != "m.reaction" || rel["event_id"] != alert.EventID || rel["key"] != o.emoji {
			t.Fatalf("reaction %d = %+v", i, fm.events[1+i])
		}
	}

	hs := homeserverURL(m.Homeserver)
	var since string
	if err := n.matrixSyncOnce(ctx, hs, m, &since); err != nil || since == "" {
		t.Fatalf("initial sync: since=%q err=%v", since, err)
	}
	// Forget the cached alert so the camera is read back from the server.
	n.mu.Lock()
	clear(n.matrixCams)
	n.mu.Unlock()
	fm.mu.Lock()
	fm.react = []matrixEvent{
		reaction("@bot:hs", alert.EventID, "🔕"), // our own seeded reaction
		reaction("@me:hs", "$unknown", "🔕"),     // not an alert
		reaction("@me:hs", alert.EventID, "👍"),  // not a mute key
		reaction("@me:hs", alert.EventID, "🕗️"), // 8 hours, with a variation selector
	}
	fm.mu.Unlock()
	if err := n.matrixSyncOnce(ctx, hs, m, &since); err != nil {
		t.Fatal(err)
	}
	if len(muted) != 1 || muted[0] != (call{"cam1", 8 * time.Hour}) {
		t.Fatalf("muted = %+v", muted)
	}
	last := fm.events[len(fm.events)-1]
	if last.Content["msgtype"] != "m.notice" || !strings.Contains(last.Content["body"].(string), "Kitchen") {
		t.Fatalf("confirmation = %v", last.Content)
	}
}
