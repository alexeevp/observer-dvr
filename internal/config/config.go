// Package config loads, validates and atomically saves Observer settings.
package config

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alexeevp/observer-dvr/internal/motion"
)

// Limits shared with the web UI.
const (
	MinFPS           = 1
	MaxFPS           = 5
	DefaultFPS       = 2
	MinMotionPercent = 0.1
	MaxMotionPercent = 100
	MaxAnalysisFPS   = 2
	MaxZones         = 16
	minZoneSize      = 0.01 // smaller zones (relative to the frame) are dropped
)

// SecretMask is shown instead of stored secrets; sending it back keeps the
// stored value.
const SecretMask = "********"

// Camera holds per-camera settings, keyed by the stable device key.
type Camera struct {
	// Capture on. A camera that is off is not opened or polled at all.
	Enabled        bool   `json:"enabled"`
	Title          string `json:"title"`
	FPS            int    `json:"fps"`
	AutoBrightness bool   `json:"autoBrightness"`
	Brightness     int    `json:"brightness"` // percent, used when AutoBrightness is off
	Width          int    `json:"width"`      // 0 = choose automatically
	Height         int    `json:"height"`
	// Changed share of the detection area, in percent, that triggers an alert.
	MotionPercent float64 `json:"motionPercent"`
	// Detection zones; empty means the whole frame.
	Zones       []motion.Zone `json:"zones"`
	Sensitivity int           `json:"sensitivity"` // per-pixel brightness delta, 1..255
	AnalysisFPS int           `json:"analysisFps"` // frames per second decoded for motion detection, 1..2
	// Motion detection off: live view only, no frame analysis, recording or
	// alerts. Saves the CPU spent on decoding frames.
	Paused bool `json:"paused"`
	// Motion alerts off: motion is still detected and recorded, but no
	// notification is sent. Kept while detection is off.
	Muted bool `json:"muted"`
	// Motion alerts are off until this Unix time in milliseconds; set from the
	// mute buttons under a messenger alert. Detection and recording go on.
	MutedUntil int64 `json:"mutedUntil,omitempty"`

	// Network camera: the URL of an MJPEG stream over HTTP. Empty for USB
	// cameras. User and Password are sent with HTTP Basic authentication.
	URL      string `json:"url,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`

	// Legacy absolute threshold in pixels of the 160x120 grid, converted to
	// MotionPercent on load.
	MotionPixels int `json:"motionPixels,omitempty"`
}

// AlertsMuted reports whether motion alerts of the camera are off at t,
// permanently or by a temporary mute.
func (c Camera) AlertsMuted(t time.Time) bool {
	return c.Muted || t.UnixMilli() < c.MutedUntil
}

// Telegram notification settings.
type Telegram struct {
	Token  string `json:"token"`
	ChatID string `json:"chatId"`
	Proxy  string `json:"proxy"` // http://, https:// or socks5:// URL
}

// Enabled reports whether Telegram is configured.
func (t Telegram) Enabled() bool { return t.Token != "" && t.ChatID != "" }

// Matrix notification settings.
type Matrix struct {
	Homeserver string `json:"homeserver"`
	User       string `json:"user"`
	Password   string `json:"password"`
	RoomID     string `json:"roomId"`
}

// Enabled reports whether Matrix is configured.
func (m Matrix) Enabled() bool {
	return m.Homeserver != "" && m.User != "" && m.Password != "" && m.RoomID != ""
}

// Auth holds web login credentials. An empty user disables auth.
type Auth struct {
	User         string `json:"user"`
	PasswordHash string `json:"passwordHash"`
	SessionKey   string `json:"sessionKey"` // hex HMAC key signing session cookies, generated when empty
}

// Storage controls record retention.
type Storage struct {
	MaxGB    float64 `json:"maxGB"`
	KeepDays int     `json:"keepDays"` // 0 = keep until MaxGB is reached
}

// Config is the whole configuration file.
type Config struct {
	Listen           string             `json:"listen"`
	DataDir          string             `json:"dataDir"`
	Auth             Auth               `json:"auth"`
	AlertCooldownSec int                `json:"alertCooldownSec"`
	WebAccessAlerts  bool               `json:"webAccessAlerts"` // alert on new web visits and failed logins
	Storage          Storage            `json:"storage"`
	Telegram         Telegram           `json:"telegram"`
	Matrix           Matrix             `json:"matrix"`
	Cameras          map[string]*Camera `json:"cameras"`
}

// Default returns a configuration with sensible defaults.
func Default() Config {
	return Config{
		Listen:           ":54654",
		DataDir:          "/var/lib/observer",
		AlertCooldownSec: 60,
		WebAccessAlerts:  true,
		Storage:          Storage{MaxGB: 20, KeepDays: 30},
		Cameras:          map[string]*Camera{},
	}
}

// DefaultCamera returns settings for a newly seen camera.
func DefaultCamera(title string) Camera {
	return Camera{
		Enabled:        true,
		Title:          title,
		FPS:            DefaultFPS,
		AutoBrightness: true,
		Brightness:     50,
		MotionPercent:  1.5,
		Sensitivity:    25,
		AnalysisFPS:    1,
	}
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Normalize clamps a camera's values into valid ranges.
func (c *Camera) Normalize() {
	c.Title = strings.TrimSpace(c.Title)
	c.FPS = clamp(c.FPS, MinFPS, MaxFPS)
	c.Brightness = clamp(c.Brightness, 0, 100)
	if c.MotionPercent == 0 && c.MotionPixels > 0 {
		c.MotionPercent = float64(c.MotionPixels) * 100 / motion.Pixels
	}
	c.MotionPixels = 0
	if c.MotionPercent == 0 {
		c.MotionPercent = DefaultCamera("").MotionPercent
	}
	c.MotionPercent = math.Round(min(max(c.MotionPercent, MinMotionPercent), MaxMotionPercent)*10) / 10
	c.Zones = normalizeZones(c.Zones)
	c.Sensitivity = clamp(c.Sensitivity, 1, 255)
	c.AnalysisFPS = clamp(c.AnalysisFPS, 1, MaxAnalysisFPS)
	if c.Width < 0 || c.Height < 0 {
		c.Width, c.Height = 0, 0
	}
	c.normalizeURL()
}

// Network reports whether the camera is a network (HTTP MJPEG) camera.
func (c Camera) Network() bool { return c.URL != "" }

// normalizeURL moves credentials written into the stream URL
// (http://user:pass@host/...) into User and Password, so the URL can be
// shown and logged without exposing them.
func (c *Camera) normalizeURL() {
	c.URL = strings.TrimSpace(c.URL)
	c.User = strings.TrimSpace(c.User)
	if c.URL == "" {
		return
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.User == nil {
		return
	}
	if c.User == "" && c.Password == "" {
		c.User = u.User.Username()
		c.Password, _ = u.User.Password()
	}
	u.User = nil
	c.URL = u.String()
}

// CheckStreamURL reports whether raw is usable as a network camera URL.
func CheckStreamURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("the URL must start with http:// or https://")
	}
	if u.Host == "" {
		return errors.New("the URL has no host")
	}
	return nil
}

// normalizeZones clips zones to the frame, drops tiny or broken ones and
// limits their number.
func normalizeZones(in []motion.Zone) []motion.Zone {
	out := make([]motion.Zone, 0, len(in))
	for _, z := range in {
		if len(out) == MaxZones {
			break
		}
		if math.IsNaN(z.X + z.Y + z.W + z.H) {
			continue
		}
		x0, y0 := min(max(z.X, 0), 1), min(max(z.Y, 0), 1)
		x1, y1 := min(max(z.X+z.W, 0), 1), min(max(z.Y+z.H, 0), 1)
		if x1-x0 < minZoneSize || y1-y0 < minZoneSize {
			continue
		}
		out = append(out, motion.Zone{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
	}
	return out
}

func (c *Config) normalize() {
	d := Default()
	if c.Listen == "" {
		c.Listen = d.Listen
	}
	if c.DataDir == "" {
		c.DataDir = d.DataDir
	}
	if c.AlertCooldownSec < 0 {
		c.AlertCooldownSec = 0
	}
	if c.Storage.MaxGB <= 0 {
		c.Storage.MaxGB = d.Storage.MaxGB
	}
	if c.Storage.KeepDays < 0 {
		c.Storage.KeepDays = 0
	}
	if c.Cameras == nil {
		c.Cameras = map[string]*Camera{}
	}
	for k, cam := range c.Cameras {
		if cam == nil {
			delete(c.Cameras, k)
			continue
		}
		cam.Normalize()
	}
	c.Telegram.Token = strings.TrimSpace(c.Telegram.Token)
	c.Telegram.ChatID = strings.TrimSpace(c.Telegram.ChatID)
	c.Telegram.Proxy = strings.TrimSpace(c.Telegram.Proxy)
	c.Matrix.Homeserver = strings.TrimSpace(c.Matrix.Homeserver)
	c.Matrix.User = strings.TrimSpace(c.Matrix.User)
	c.Matrix.RoomID = strings.TrimSpace(c.Matrix.RoomID)
	if c.Auth.SessionKey == "" {
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		c.Auth.SessionKey = hex.EncodeToString(key)
	}
}

func (c Config) clone() Config {
	out := c
	out.Cameras = make(map[string]*Camera, len(c.Cameras))
	for k, v := range c.Cameras {
		cp := *v
		cp.Zones = slices.Clone(v.Zones)
		out.Cameras[k] = &cp
	}
	return out
}

// Store is a concurrency-safe configuration holder backed by a JSON file.
type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

// Load reads the configuration file, creating it with defaults if missing.
func Load(path string) (*Store, error) {
	s := &Store{path: path, cfg: Default()}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.cfg.normalize()
		return s, s.save()
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(data, &s.cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	newKey := s.cfg.Auth.SessionKey == ""
	s.cfg.normalize()
	if newKey {
		// Keep the generated key, so web sessions survive restarts. Best
		// effort: with a read-only file sessions only end at restart.
		_ = s.save()
	}
	return s, nil
}

// Get returns a deep copy of the current configuration.
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.clone()
}

// Update applies fn to the configuration and saves it.
func (s *Store) Update(fn func(*Config)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cfg.clone()
	fn(&next)
	next.normalize()
	prev := s.cfg
	s.cfg = next
	if err := s.save(); err != nil {
		s.cfg = prev
		return err
	}
	return nil
}

// Camera returns the settings for a device key, creating defaults if needed.
func (s *Store) Camera(key, defaultTitle string) Camera {
	s.mu.RLock()
	c, ok := s.cfg.Cameras[key]
	s.mu.RUnlock()
	if ok {
		return *c
	}
	def := DefaultCamera(defaultTitle)
	_ = s.Update(func(cfg *Config) {
		if _, exists := cfg.Cameras[key]; !exists {
			cp := def
			cfg.Cameras[key] = &cp
		}
	})
	s.mu.RLock()
	defer s.mu.RUnlock()
	if c, ok := s.cfg.Cameras[key]; ok {
		return *c
	}
	return def
}

// save writes the file atomically. Caller must hold the write lock.
func (s *Store) save() error {
	data, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	// Keep the owner of an existing file, so running a CLI command as root
	// does not make the config unreadable for the service user.
	if fi, err := os.Stat(s.path); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
			_ = os.Chown(tmp, int(st.Uid), int(st.Gid))
		}
	}
	return os.Rename(tmp, s.path)
}

const pbkdf2Iter = 120000

// HashPassword returns a salted PBKDF2-SHA256 hash in the form
// "pbkdf2-sha256$<iterations>$<salt hex>$<key hex>".
func HashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iter, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter, hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

// CheckPassword verifies a password against a hash made by HashPassword.
func CheckPassword(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 {
		return false
	}
	salt, err1 := hex.DecodeString(parts[2])
	want, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}
