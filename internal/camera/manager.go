// Package camera discovers USB cameras, captures frames, runs motion
// detection and records incidents. Cameras are hot-pluggable: the device
// list is rescanned every two seconds.
package camera

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
	"github.com/alexeevp/observer-dvr/internal/notify"
	"github.com/alexeevp/observer-dvr/internal/records"
	"github.com/alexeevp/observer-dvr/internal/v4l2"
)

const (
	scanInterval      = 2 * time.Second
	retentionInterval = 10 * time.Minute
	minFreeBytes      = 1 << 30
)

// Frame is one captured JPEG image.
type Frame struct {
	Time time.Time
	JPEG []byte
}

// Info is the public state of a camera.
type Info struct {
	ID            string        `json:"id"`
	Title         string        `json:"title"`
	Device        string        `json:"device"` // stable path (by-id / by-path)
	Node          string        `json:"node"`   // current /dev/videoN
	Type          string        `json:"type"`
	Network       bool          `json:"network"` // HTTP MJPEG camera added by URL
	Online        bool          `json:"online"`
	Error         string        `json:"error,omitempty"`
	Format        string        `json:"format"`
	Width         int           `json:"width"`
	Height        int           `json:"height"`
	Resolutions   []string      `json:"resolutions"`
	HasBrightness bool          `json:"hasBrightness"`
	LastFrame     int64         `json:"lastFrame"`
	Recording     bool          `json:"recording"`
	Settings      config.Camera `json:"settings"`
}

// ErrNotFound is returned for unknown camera ids.
var ErrNotFound = errors.New("camera not found")

// ErrNotNetwork is returned when a USB camera is asked to be removed.
var ErrNotNetwork = errors.New("only network cameras can be removed")

// Manager owns all camera workers.
type Manager struct {
	cfg    *config.Store
	recs   *records.Store
	notify *notify.Notifier
	log    *slog.Logger
	demo   bool

	mu      sync.Mutex         // guards workers against the API handlers
	workers map[string]*worker // by device key; written only by scan

	// Used only by scan.
	nonCapture map[string]bool // key|node of nodes that are not capture devices
	warned     map[string]bool // key|node of nodes that could not be opened

	wg        sync.WaitGroup
	retention chan struct{}
	rescan    chan chan struct{} // scan now; the channel is closed when done
}

// NewManager creates a manager. In demo mode two synthetic cameras are used
// instead of real devices.
func NewManager(cfg *config.Store, recs *records.Store, n *notify.Notifier, log *slog.Logger, demo bool) *Manager {
	return &Manager{
		cfg: cfg, recs: recs, notify: n, log: log, demo: demo,
		workers:    map[string]*worker{},
		nonCapture: map[string]bool{},
		warned:     map[string]bool{},
		retention:  make(chan struct{}, 1),
		rescan:     make(chan chan struct{}),
	}
}

// Run scans for cameras and enforces retention until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	m.enforceRetention()
	m.scan(ctx)
	scan := time.NewTicker(scanInterval)
	ret := time.NewTicker(retentionInterval)
	defer scan.Stop()
	defer ret.Stop()
	for {
		select {
		case <-ctx.Done():
			m.mu.Lock()
			for _, w := range m.workers {
				w.stop()
			}
			m.mu.Unlock()
			m.wg.Wait()
			return
		case <-scan.C:
			m.scan(ctx)
		case <-ret.C:
			m.enforceRetention()
		case <-m.retention:
			m.enforceRetention()
		case done := <-m.rescan:
			m.scan(ctx)
			close(done)
		}
	}
}

func (m *Manager) kickRetention() {
	select {
	case m.retention <- struct{}{}:
	default:
	}
}

func (m *Manager) enforceRetention() {
	st := m.cfg.Get().Storage
	m.recs.Enforce(int64(st.MaxGB*(1<<30)), st.KeepDays, minFreeBytes)
}

type devNode struct {
	key     string // stable identifier used in the config
	link    string // stable path shown in the UI
	node    string // resolved /dev/videoN, or the URL of a network camera
	network bool
}

// networkPrefix starts the config key of every network camera.
const networkPrefix = "net-"

// networkCameras lists the network cameras in the config. Their node is the
// URL, so a changed URL starts a new worker.
func networkCameras(cfg config.Config) []devNode {
	var out []devNode
	for key, c := range cfg.Cameras {
		if strings.HasPrefix(key, networkPrefix) && c.Network() {
			out = append(out, devNode{key: key, link: c.URL, node: c.URL, network: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

func discover() []devNode {
	seen := map[string]bool{}
	var out []devNode
	for _, dir := range []string{"/dev/v4l/by-id", "/dev/v4l/by-path"} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			link := filepath.Join(dir, e.Name())
			node, err := filepath.EvalSymlinks(link)
			if err != nil || seen[node] {
				continue
			}
			seen[node] = true
			out = append(out, devNode{key: e.Name(), link: link, node: node})
		}
	}
	nodes, _ := filepath.Glob("/dev/video*")
	sort.Strings(nodes)
	for _, node := range nodes {
		if !seen[node] {
			out = append(out, devNode{key: filepath.Base(node), link: node, node: node})
		}
	}
	return out
}

func idFor(key string) string {
	h := sha1.Sum([]byte(key))
	return hex.EncodeToString(h[:4])
}

func (m *Manager) scan(ctx context.Context) {
	var nodes []devNode
	if m.demo {
		nodes = []devNode{
			{key: "demo-1", link: "demo://camera-1", node: "demo://camera-1"},
			{key: "demo-2", link: "demo://camera-2", node: "demo://camera-2"},
		}
	} else {
		nodes = discover()
	}
	nodes = append(nodes, networkCameras(m.cfg.Get())...)
	present := map[string]devNode{}
	pairs := map[string]bool{} // key|node
	for _, d := range nodes {
		present[d.key] = d
		pairs[d.key+"|"+d.node] = true
	}

	// Only scan, on the Run goroutine, changes m.workers, so it reads the map
	// without the lock. The lock is held just for the writes: probing devices
	// and creating workers (which may write the config) must not block the
	// API handlers that list cameras or serve snapshots.
	m.mu.Lock()
	for key, w := range m.workers {
		if d, ok := present[key]; !ok || d.node != w.node {
			w.stop()
			delete(m.workers, key)
			if w.network {
				m.log.Info("network camera stopped", "camera", w.title(), "url", w.link)
			} else {
				m.log.Info("camera disconnected", "camera", w.title(), "device", w.link)
			}
		}
	}
	m.mu.Unlock()
	for k := range m.nonCapture {
		if !pairs[k] {
			delete(m.nonCapture, k)
		}
	}
	for k := range m.warned {
		if !pairs[k] {
			delete(m.warned, k)
		}
	}
	for _, d := range nodes {
		if _, ok := m.workers[d.key]; ok {
			continue
		}
		pair := d.key + "|" + d.node
		if m.nonCapture[pair] {
			continue
		}
		var info v4l2.Info
		if d.network {
			info = v4l2.Info{Driver: "Network", Card: "MJPEG over HTTP", Capture: true}
		} else if m.demo {
			info = v4l2.Info{Driver: "demo", Card: "Synthetic camera " + d.key[len(d.key)-1:], Capture: true}
		} else {
			var err error
			info, err = v4l2.QueryInfo(d.node)
			if err != nil {
				if !m.warned[pair] {
					m.warned[pair] = true
					m.log.Warn("cannot open video device", "device", d.node, "err", err)
				}
				continue
			}
		}
		if !info.Capture {
			m.nonCapture[pair] = true
			m.log.Debug("skipping non-capture video node", "device", d.node, "card", info.Card)
			continue
		}
		w := newWorker(m, d, info)
		wctx, cancel := context.WithCancel(ctx)
		w.cancel = cancel
		m.mu.Lock()
		m.workers[d.key] = w
		m.mu.Unlock()
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer cancel()
			w.run(wctx)
		}()
		if d.network {
			m.log.Info("network camera added", "camera", w.title(), "url", d.link)
		} else {
			m.log.Info("camera connected", "camera", w.title(), "card", info.Card, "device", d.link, "node", d.node)
		}
	}
}

func (m *Manager) byID(id string) (*worker, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.workers {
		if w.id == id {
			return w, true
		}
	}
	return nil, false
}

// List returns all connected cameras ordered by title.
func (m *Manager) List() []Info {
	m.mu.Lock()
	ws := make([]*worker, 0, len(m.workers))
	for _, w := range m.workers {
		ws = append(ws, w)
	}
	m.mu.Unlock()
	out := make([]Info, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.info())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Snapshot returns the latest frame of a camera and whether an incident is
// being recorded.
func (m *Manager) Snapshot(id string) (f Frame, recording, ok bool) {
	w, found := m.byID(id)
	if !found {
		return Frame{}, false, false
	}
	p := w.latest.Load()
	if p == nil || !w.isOnline() {
		return Frame{}, false, false
	}
	return *p, w.recording.Load(), true
}

// Update saves new settings for a camera and applies them.
func (m *Manager) Update(id string, s config.Camera) (Info, error) {
	w, ok := m.byID(id)
	if !ok {
		return Info{}, ErrNotFound
	}
	old := w.settings()
	if w.network {
		if s.Password == config.SecretMask {
			s.Password = old.Password
		}
		if strings.TrimSpace(s.URL) == "" {
			s.URL = old.URL
		}
		if err := config.CheckStreamURL(s.URL); err != nil {
			return Info{}, err
		}
	}
	s.Normalize()
	if s.Title == "" {
		s.Title = old.Title
	}
	if w.network {
		// The resolution is chosen on the camera itself.
		s.Width, s.Height = 0, 0
	} else {
		s.URL, s.User, s.Password = "", "", ""
		if s.Width != 0 || s.Height != 0 {
			if !w.supportsSize(v4l2.Size{Width: s.Width, Height: s.Height}) {
				return Info{}, fmt.Errorf("unsupported resolution %dx%d", s.Width, s.Height)
			}
		}
	}
	s.MutedUntil = old.MutedUntil // owned by MuteFor and SetMonitoring
	s.Enabled = old.Enabled       // owned by SetMonitoring
	if err := m.cfg.Update(func(c *config.Config) {
		cp := s
		c.Cameras[w.key] = &cp
	}); err != nil {
		return Info{}, err
	}
	w.setSettings(s)
	switch {
	case old.FPS != s.FPS || old.Width != s.Width || old.Height != s.Height ||
		old.URL != s.URL || old.User != s.User || old.Password != s.Password:
		w.requestRestart()
		m.log.Info("camera settings changed, restarting capture", "camera", s.Title)
	case old.AutoBrightness != s.AutoBrightness || old.Brightness != s.Brightness:
		w.applyControlsLive()
		m.log.Info("camera brightness changed", "camera", s.Title, "auto", s.AutoBrightness, "brightness", s.Brightness)
	default:
		m.log.Info("camera settings saved", "camera", s.Title)
	}
	m.logMonitoring(old, s)
	return w.info(), nil
}

// AddNetwork adds a network camera that streams MJPEG over HTTP and starts
// capturing from it.
func (m *Manager) AddNetwork(title, rawURL, user, password string) (Info, error) {
	if err := config.CheckStreamURL(rawURL); err != nil {
		return Info{}, err
	}
	c := config.DefaultCamera(strings.TrimSpace(title))
	c.URL, c.User, c.Password = rawURL, user, password
	c.Normalize()
	if c.Title == "" {
		if u, err := url.Parse(c.URL); err == nil {
			c.Title = u.Hostname()
		}
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	key := networkPrefix + hex.EncodeToString(b)
	if err := m.cfg.Update(func(cfg *config.Config) {
		cp := c
		cfg.Cameras[key] = &cp
	}); err != nil {
		return Info{}, err
	}
	m.scanNow()
	if w, ok := m.byID(idFor(key)); ok {
		return w.info(), nil
	}
	return Info{ID: idFor(key), Title: c.Title, Device: c.URL, Network: true, Settings: c}, nil
}

// Remove deletes a network camera and its settings. Its records are kept.
func (m *Manager) Remove(id string) error {
	w, ok := m.byID(id)
	if !ok {
		return ErrNotFound
	}
	if !w.network {
		return ErrNotNetwork
	}
	if err := m.cfg.Update(func(cfg *config.Config) {
		delete(cfg.Cameras, w.key)
	}); err != nil {
		return err
	}
	m.scanNow()
	return nil
}

// scanNow runs a device scan on the Run goroutine and waits for it, so a
// camera added or removed through the API is in the list right away.
func (m *Manager) scanNow() {
	done := make(chan struct{})
	select {
	case m.rescan <- done:
	case <-time.After(5 * time.Second):
		return // the next periodic scan picks the change up
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

// SetMonitoring turns a camera, its motion detection and its motion alerts
// on or off; nil leaves a value unchanged. A camera turned off is not opened
// or polled until it is turned on again. With detection off the camera keeps
// streaming for the live view, but frames are not analysed, recorded or
// alerted on. The alerts setting is kept while detection is off.
func (m *Manager) SetMonitoring(id string, enabled, detect, notify *bool) (Info, error) {
	w, ok := m.byID(id)
	if !ok {
		return Info{}, ErrNotFound
	}
	old := w.settings()
	s := old
	if enabled != nil {
		s.Enabled = *enabled
	}
	if detect != nil {
		s.Paused = !*detect
	}
	if notify != nil {
		// An explicit choice in the UI also ends a temporary mute.
		s.Muted, s.MutedUntil = !*notify, 0
	}
	if s.Enabled == old.Enabled && s.Paused == old.Paused && s.Muted == old.Muted && s.MutedUntil == old.MutedUntil {
		return w.info(), nil
	}
	if err := m.cfg.Update(func(c *config.Config) {
		cp := s
		c.Cameras[w.key] = &cp
	}); err != nil {
		return Info{}, err
	}
	w.setSettings(s)
	if s.Enabled != old.Enabled {
		w.requestRestart()
	}
	m.logMonitoring(old, s)
	return w.info(), nil
}

// MuteFor turns motion alerts of a camera off for d, replacing any earlier
// temporary mute. Detection and recording go on. It returns the camera title
// and the end of the mute.
func (m *Manager) MuteFor(id string, d time.Duration) (string, time.Time, error) {
	w, ok := m.byID(id)
	if !ok {
		return "", time.Time{}, ErrNotFound
	}
	until := time.Now().Add(d).Truncate(time.Second)
	s := w.settings()
	s.MutedUntil = until.UnixMilli()
	if err := m.cfg.Update(func(c *config.Config) {
		cp := s
		c.Cameras[w.key] = &cp
	}); err != nil {
		return "", time.Time{}, err
	}
	w.setSettings(s)
	m.log.Info("motion alerts muted", "camera", s.Title, "until", until.Format("2006-01-02 15:04:05"))
	return s.Title, until, nil
}

func (m *Manager) logMonitoring(old, s config.Camera) {
	if old.Enabled != s.Enabled {
		if s.Enabled {
			m.log.Info("camera turned on", "camera", s.Title)
		} else {
			m.log.Info("camera turned off", "camera", s.Title)
		}
	}
	if old.Paused != s.Paused {
		if s.Paused {
			m.log.Info("motion detection turned off", "camera", s.Title)
		} else {
			m.log.Info("motion detection turned on", "camera", s.Title)
		}
	}
	if old.Muted != s.Muted {
		if s.Muted {
			m.log.Info("motion alerts turned off", "camera", s.Title)
		} else {
			m.log.Info("motion alerts turned on", "camera", s.Title)
		}
	}
}
