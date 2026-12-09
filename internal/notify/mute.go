package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"observer/internal/config"
)

// MuteFunc turns motion alerts of a camera off for d. It returns the camera
// title and the end of the mute.
type MuteFunc func(cameraID string, d time.Duration) (title string, until time.Time, err error)

// SetMuteHandler installs the handler called when a mute button under an
// alert is pressed. Call it before Run.
func (n *Notifier) SetMuteHandler(f MuteFunc) { n.mute = f }

type muteOption struct {
	key   string // used in Telegram callback data
	d     time.Duration
	label string // Telegram button text
	emoji string // Matrix reaction key
}

var muteOptions = []muteOption{
	{key: "1h", d: time.Hour, label: "🔕 1 hour", emoji: "🕐"},
	{key: "8h", d: 8 * time.Hour, label: "🔕 8 hours", emoji: "🕗"},
}

const (
	matrixMuteHint    = "React 🕐 to mute this camera for 1 hour, 🕗 for 8 hours."
	matrixCameraField = "observer.camera" // custom content field of alert messages
	maxMatrixAlerts   = 512               // remembered alert event ids

	pollIdle  = 10 * time.Second // re-check interval while a messenger is off
	pollRetry = 30 * time.Second // pause after a failed poll
)

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (n *Notifier) applyMute(cameraID string, d time.Duration) (string, error) {
	title, until, err := n.mute(cameraID, d)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("🔕 %s: motion alerts muted until %s", title, until.Format("2006-01-02 15:04")), nil
}

// ---- Telegram ----

func (n *Notifier) telegramButtons(a Alert) string {
	if a.CameraID == "" || n.mute == nil {
		return ""
	}
	row := make([]map[string]string, 0, len(muteOptions))
	for _, o := range muteOptions {
		row = append(row, map[string]string{"text": o.label, "callback_data": "mute:" + a.CameraID + ":" + o.key})
	}
	b, _ := json.Marshal(map[string]any{"inline_keyboard": [][]map[string]string{row}})
	return string(b)
}

type tgCallback struct {
	ID   string `json:"id"`
	Data string `json:"data"`
	From struct {
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
	} `json:"from"`
	Message *struct {
		Chat struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"chat"`
	} `json:"message"`
}

// telegramPoll receives mute button presses with long polling.
func (n *Notifier) telegramPoll(ctx context.Context) {
	var token string
	var offset int64
	failing := false
	for ctx.Err() == nil {
		t := n.cfg().Telegram
		if !t.Enabled() {
			if !sleepCtx(ctx, pollIdle) {
				return
			}
			continue
		}
		if t.Token != token {
			token, offset = t.Token, 0
		}
		var updates []struct {
			UpdateID      int64       `json:"update_id"`
			CallbackQuery *tgCallback `json:"callback_query"`
		}
		form := url.Values{
			"timeout":         {"50"},
			"allowed_updates": {`["callback_query"]`},
		}
		if offset != 0 {
			form.Set("offset", strconv.FormatInt(offset, 10))
		}
		if err := n.telegramCall(ctx, t, "getUpdates", form, &updates); err != nil {
			if ctx.Err() != nil {
				return
			}
			if !failing {
				n.log.Warn("telegram: cannot receive button presses", "err", err)
				failing = true
			}
			if !sleepCtx(ctx, pollRetry) {
				return
			}
			continue
		}
		if failing {
			n.log.Info("telegram: receiving button presses again")
			failing = false
		}
		for _, u := range updates {
			offset = u.UpdateID + 1
			if u.CallbackQuery != nil {
				n.telegramPress(ctx, t, u.CallbackQuery)
			}
		}
	}
}

func (n *Notifier) telegramPress(ctx context.Context, t config.Telegram, cq *tgCallback) {
	answer := func(text string) {
		form := url.Values{"callback_query_id": {cq.ID}, "text": {text}}
		if err := n.telegramCall(ctx, t, "answerCallbackQuery", form, nil); err != nil {
			n.log.Debug("telegram: cannot answer button press", "err", err)
		}
	}
	// Only presses in the configured chat count.
	if cq.Message == nil || !telegramSameChat(t.ChatID, cq.Message.Chat.ID, cq.Message.Chat.Username) {
		answer("Not allowed here")
		return
	}
	parts := strings.Split(cq.Data, ":")
	if len(parts) != 3 || parts[0] != "mute" {
		answer("")
		return
	}
	var opt *muteOption
	for i := range muteOptions {
		if muteOptions[i].key == parts[2] {
			opt = &muteOptions[i]
		}
	}
	if opt == nil {
		answer("")
		return
	}
	text, err := n.applyMute(parts[1], opt.d)
	if err != nil {
		n.log.Warn("telegram: mute failed", "camera", parts[1], "err", err)
		answer("Cannot mute: " + err.Error())
		return
	}
	answer(text)
	who := cq.From.FirstName
	if cq.From.Username != "" {
		who = "@" + cq.From.Username
	}
	msg := text
	if who != "" {
		msg += " by " + who
	}
	if err := n.telegramCall(ctx, t, "sendMessage", url.Values{"chat_id": {t.ChatID}, "text": {msg}}, nil); err != nil {
		n.log.Warn("telegram: cannot confirm mute", "err", err)
	}
}

// telegramSameChat matches the configured chat (numeric id or @username)
// against the chat a button was pressed in.
func telegramSameChat(cfg string, id int64, username string) bool {
	cfg = strings.TrimSpace(cfg)
	if name, ok := strings.CutPrefix(cfg, "@"); ok {
		return username != "" && strings.EqualFold(name, username)
	}
	return cfg == strconv.FormatInt(id, 10)
}

// ---- Matrix ----

func (n *Notifier) rememberMatrixAlert(eventID, cameraID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.matrixCams) >= maxMatrixAlerts {
		clear(n.matrixCams) // older alerts are looked up on the server
	}
	n.matrixCams[eventID] = cameraID
}

// matrixPoll receives mute reactions with /sync long polling.
func (n *Notifier) matrixPoll(ctx context.Context) {
	var key, since string
	failing := false
	for ctx.Err() == nil {
		m := n.cfg().Matrix
		if !m.Enabled() {
			if !sleepCtx(ctx, pollIdle) {
				return
			}
			continue
		}
		hs := homeserverURL(m.Homeserver)
		if k := hs + "|" + m.User + "|" + m.RoomID; k != key {
			key, since = k, ""
		}
		err := n.matrixSyncOnce(ctx, hs, m, &since)
		if errors.Is(err, errUnauthorized) {
			n.mu.Lock()
			n.matrixToken = ""
			n.mu.Unlock()
			err = n.matrixSyncOnce(ctx, hs, m, &since)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !failing {
				n.log.Warn("matrix: cannot receive reactions", "err", err)
				failing = true
			}
			if !sleepCtx(ctx, pollRetry) {
				return
			}
			continue
		}
		if failing {
			n.log.Info("matrix: receiving reactions again")
			failing = false
		}
	}
}

type matrixEvent struct {
	Type    string         `json:"type"`
	Sender  string         `json:"sender"`
	EventID string         `json:"event_id"`
	Content map[string]any `json:"content"`
}

func (n *Notifier) matrixSyncOnce(ctx context.Context, hs string, m config.Matrix, since *string) error {
	token, err := n.matrixLogin(ctx, hs, m)
	if err != nil {
		return err
	}
	room, err := n.matrixRoom(ctx, hs, token, m.RoomID)
	if err != nil {
		return err
	}
	filter, _ := json.Marshal(map[string]any{
		"presence":     map[string]any{"types": []string{}},
		"account_data": map[string]any{"types": []string{}},
		"room": map[string]any{
			"rooms":        []string{room},
			"timeline":     map[string]any{"types": []string{"m.reaction"}, "limit": 50},
			"state":        map[string]any{"types": []string{}},
			"ephemeral":    map[string]any{"types": []string{}},
			"account_data": map[string]any{"types": []string{}},
		},
	})
	q := url.Values{"filter": {string(filter)}, "timeout": {"0"}}
	initial := *since == ""
	if !initial {
		q.Set("since", *since)
		q.Set("timeout", "30000")
	}
	var r struct {
		NextBatch string `json:"next_batch"`
		Rooms     struct {
			Join map[string]struct {
				Timeline struct {
					Events []matrixEvent `json:"events"`
				} `json:"timeline"`
			} `json:"join"`
		} `json:"rooms"`
	}
	if err := matrixDo(ctx, http.MethodGet, hs+"/_matrix/client/v3/sync?"+q.Encode(), token, "application/json", nil, &r); err != nil {
		if errors.Is(err, errUnauthorized) {
			return err
		}
		return fmt.Errorf("sync: %w", err)
	}
	*since = r.NextBatch
	if initial {
		return nil // skip reactions sent before we started listening
	}
	n.mu.Lock()
	self := n.matrixUser
	n.mu.Unlock()
	if self == "" {
		return errors.New("login did not return the user id")
	}
	for _, ev := range r.Rooms.Join[room].Timeline.Events {
		if ev.Type != "m.reaction" || ev.Sender == self {
			continue
		}
		rel, _ := ev.Content["m.relates_to"].(map[string]any)
		target, _ := rel["event_id"].(string)
		emoji, _ := rel["key"].(string)
		var opt *muteOption
		for i := range muteOptions {
			if strings.TrimSuffix(emoji, "️") == muteOptions[i].emoji {
				opt = &muteOptions[i]
			}
		}
		if opt == nil || target == "" {
			continue
		}
		cam, err := n.matrixAlertCamera(ctx, hs, token, room, target, self)
		if err != nil {
			n.log.Warn("matrix: cannot look up alert for reaction", "err", err)
			continue
		}
		if cam == "" {
			continue // a reaction to something else
		}
		text, err := n.applyMute(cam, opt.d)
		if err != nil {
			n.log.Warn("matrix: mute failed", "camera", cam, "err", err)
			text = "Cannot mute: " + err.Error()
		} else {
			text += " by " + ev.Sender
		}
		if _, err := matrixSendEvent(ctx, hs, token, room, "m.room.message",
			map[string]any{"msgtype": "m.notice", "body": text}); err != nil {
			n.log.Warn("matrix: cannot confirm mute", "err", err)
		}
	}
	return nil
}

// matrixAlertCamera returns the camera id of an alert message sent by us, or
// "" if the event is not one.
func (n *Notifier) matrixAlertCamera(ctx context.Context, hs, token, room, eventID, self string) (string, error) {
	n.mu.Lock()
	cam, ok := n.matrixCams[eventID]
	n.mu.Unlock()
	if ok {
		return cam, nil
	}
	var ev matrixEvent
	u := hs + "/_matrix/client/v3/rooms/" + url.PathEscape(room) + "/event/" + url.PathEscape(eventID)
	if err := matrixDo(ctx, http.MethodGet, u, token, "application/json", nil, &ev); err != nil {
		return "", err
	}
	if ev.Sender != self {
		return "", nil
	}
	cam, _ = ev.Content[matrixCameraField].(string)
	if cam != "" {
		n.rememberMatrixAlert(eventID, cam)
	}
	return cam, nil
}
