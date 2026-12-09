// Package notify delivers motion alerts to Telegram and Matrix. Every alert
// is also written to the log at the ALERT level.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"observer/internal/config"
	"observer/internal/logx"
)

// Alert is a single notification.
type Alert struct {
	Time   time.Time
	Camera string
	Text   string
	Image  []byte // JPEG, optional
}

// Notifier queues alerts and delivers them in the background so capture
// loops never wait on the network.
type Notifier struct {
	cfg func() config.Config
	log *slog.Logger
	ch  chan Alert

	mu          sync.Mutex
	matrixKey   string // homeserver|user|password the cached token belongs to
	matrixToken string
	matrixRooms map[string]string // configured room id or alias -> joined room id
	tgProxy     string            // proxy setting tgClient was built for
	tgClient    *http.Client
}

// New creates a notifier. cfg is called for every alert, so settings changes
// apply immediately.
func New(cfg func() config.Config, log *slog.Logger) *Notifier {
	return &Notifier{cfg: cfg, log: log, ch: make(chan Alert, 32), matrixRooms: map[string]string{}}
}

// Send logs the alert and queues it for delivery. It never blocks.
func (n *Notifier) Send(a Alert) {
	n.log.Log(context.Background(), logx.LevelAlert, a.Text, "camera", a.Camera)
	cfg := n.cfg()
	if !cfg.Telegram.Enabled() && !cfg.Matrix.Enabled() {
		return
	}
	select {
	case n.ch <- a:
	default:
		n.log.Warn("notification queue is full, alert dropped", "camera", a.Camera)
	}
}

// Run delivers queued alerts until ctx is cancelled.
func (n *Notifier) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-n.ch:
			dctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			if err := n.deliver(dctx, a); err != nil {
				n.log.Error("alert delivery failed", "err", err)
			}
			cancel()
		}
	}
}

// Test sends a test message to every configured channel synchronously.
func (n *Notifier) Test(ctx context.Context) error {
	cfg := n.cfg()
	if !cfg.Telegram.Enabled() && !cfg.Matrix.Enabled() {
		return errors.New("no messenger is configured")
	}
	return n.deliver(ctx, Alert{Time: time.Now(), Text: "Observer: test notification"})
}

func (n *Notifier) deliver(ctx context.Context, a Alert) error {
	cfg := n.cfg()
	var errs []error
	if cfg.Telegram.Enabled() {
		if err := n.telegram(ctx, cfg.Telegram, a); err != nil {
			errs = append(errs, fmt.Errorf("telegram: %w", err))
		} else {
			n.log.Info("telegram: alert sent", "camera", a.Camera)
		}
	}
	if cfg.Matrix.Enabled() {
		if err := n.matrix(ctx, cfg.Matrix, a); err != nil {
			errs = append(errs, fmt.Errorf("matrix: %w", err))
		} else {
			n.log.Info("matrix: alert sent", "camera", a.Camera)
		}
	}
	return errors.Join(errs...)
}

// ---- Telegram ----

// telegramClient returns the HTTP client for the configured proxy. The client
// is reused until the proxy setting changes, so idle connections to the proxy
// are pooled instead of piling up with every alert.
func (n *Notifier) telegramClient(proxy string) (*http.Client, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.tgClient != nil && n.tgProxy == proxy {
		return n.tgClient, nil
	}
	client := &http.Client{Timeout: 60 * time.Second}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" {
			return nil, errors.New("invalid proxy URL")
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = http.ProxyURL(u)
		client.Transport = tr
	}
	if n.tgClient != nil {
		n.tgClient.CloseIdleConnections()
	}
	n.tgClient, n.tgProxy = client, proxy
	return client, nil
}

func (n *Notifier) telegram(ctx context.Context, t config.Telegram, a Alert) error {
	client, err := n.telegramClient(t.Proxy)
	if err != nil {
		return err
	}
	base := "https://api.telegram.org/bot" + t.Token + "/"

	var req *http.Request
	if len(a.Image) > 0 {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("chat_id", t.ChatID)
		_ = mw.WriteField("caption", a.Text)
		fw, _ := mw.CreateFormFile("photo", "alert.jpg")
		_, _ = fw.Write(a.Image)
		_ = mw.Close()
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"sendPhoto", &body)
		if err == nil {
			req.Header.Set("Content-Type", mw.FormDataContentType())
		}
	} else {
		form := url.Values{"chat_id": {t.ChatID}, "text": {a.Text}}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"sendMessage", strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	if err != nil {
		return scrub(err, t.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return scrub(err, t.Token)
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := json.Unmarshal(data, &r); err != nil {
		return fmt.Errorf("HTTP %d: unexpected response", resp.StatusCode)
	}
	if !r.OK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, r.Description)
	}
	return nil
}

// scrub removes the bot token from errors, because net/http errors include
// the request URL.
func scrub(err error, secret string) error {
	if secret == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "***"))
}

// ---- Matrix ----

var errUnauthorized = errors.New("unauthorized")

func homeserverURL(hs string) string {
	hs = strings.TrimRight(hs, "/")
	if !strings.Contains(hs, "://") {
		hs = "https://" + hs
	}
	return hs
}

func (n *Notifier) matrix(ctx context.Context, m config.Matrix, a Alert) error {
	err := n.matrixSend(ctx, m, a)
	if errors.Is(err, errUnauthorized) {
		n.mu.Lock()
		n.matrixToken = ""
		n.mu.Unlock()
		err = n.matrixSend(ctx, m, a)
	}
	return err
}

func (n *Notifier) matrixSend(ctx context.Context, m config.Matrix, a Alert) error {
	hs := homeserverURL(m.Homeserver)
	token, err := n.matrixLogin(ctx, hs, m)
	if err != nil {
		return err
	}
	room, err := n.matrixRoom(ctx, hs, token, m.RoomID)
	if err != nil {
		return err
	}
	if len(a.Image) > 0 {
		var up struct {
			ContentURI string `json:"content_uri"`
		}
		u := hs + "/_matrix/media/v3/upload?filename=alert.jpg"
		if err := matrixDo(ctx, http.MethodPost, u, token, "image/jpeg", a.Image, &up); err != nil {
			return fmt.Errorf("upload: %w", err)
		}
		img := map[string]any{
			"msgtype": "m.image",
			"body":    "alert.jpg",
			"url":     up.ContentURI,
			"info":    map[string]any{"mimetype": "image/jpeg", "size": len(a.Image)},
		}
		if err := matrixMessage(ctx, hs, token, room, img); err != nil {
			return err
		}
	}
	return matrixMessage(ctx, hs, token, room, map[string]any{"msgtype": "m.text", "body": a.Text})
}

func (n *Notifier) matrixLogin(ctx context.Context, hs string, m config.Matrix) (string, error) {
	key := hs + "|" + m.User + "|" + m.Password
	n.mu.Lock()
	if n.matrixKey == key && n.matrixToken != "" {
		t := n.matrixToken
		n.mu.Unlock()
		return t, nil
	}
	n.mu.Unlock()

	body, _ := json.Marshal(map[string]any{
		"type":                        "m.login.password",
		"identifier":                  map[string]string{"type": "m.id.user", "user": m.User},
		"password":                    m.Password,
		"initial_device_display_name": "Observer",
	})
	var r struct {
		AccessToken string `json:"access_token"`
	}
	if err := matrixDo(ctx, http.MethodPost, hs+"/_matrix/client/v3/login", "", "application/json", body, &r); err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	n.mu.Lock()
	n.matrixKey, n.matrixToken = key, r.AccessToken
	n.matrixRooms = map[string]string{}
	n.mu.Unlock()
	return r.AccessToken, nil
}

// matrixRoom joins the room (accepts an id or an alias) once and caches the id.
func (n *Notifier) matrixRoom(ctx context.Context, hs, token, room string) (string, error) {
	n.mu.Lock()
	id, ok := n.matrixRooms[room]
	n.mu.Unlock()
	if ok {
		return id, nil
	}
	var r struct {
		RoomID string `json:"room_id"`
	}
	u := hs + "/_matrix/client/v3/join/" + url.PathEscape(room)
	if err := matrixDo(ctx, http.MethodPost, u, token, "application/json", []byte("{}"), &r); err != nil {
		if errors.Is(err, errUnauthorized) {
			return "", err
		}
		return "", fmt.Errorf("join %s: %w", room, err)
	}
	if r.RoomID == "" {
		r.RoomID = room
	}
	n.mu.Lock()
	n.matrixRooms[room] = r.RoomID
	n.mu.Unlock()
	return r.RoomID, nil
}

func matrixMessage(ctx context.Context, hs, token, room string, content map[string]any) error {
	body, _ := json.Marshal(content)
	txn := fmt.Sprintf("observer-%d", time.Now().UnixNano())
	u := hs + "/_matrix/client/v3/rooms/" + url.PathEscape(room) + "/send/m.room.message/" + txn
	if err := matrixDo(ctx, http.MethodPut, u, token, "application/json", body, nil); err != nil {
		return fmt.Errorf("send: %w", err)
	}
	return nil
}

func matrixDo(ctx context.Context, method, u, token, ctype string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", ctype)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized && token != "" {
		return errUnauthorized
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			ErrCode string `json:"errcode"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.ErrCode != "" {
			return fmt.Errorf("HTTP %d: %s %s", resp.StatusCode, e.ErrCode, e.Error)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("bad response: %w", err)
		}
	}
	return nil
}
