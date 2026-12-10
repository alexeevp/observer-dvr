// Package web serves the HTTP UI and JSON API.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexeevp/observer-dvr/internal/camera"
	"github.com/alexeevp/observer-dvr/internal/config"
	"github.com/alexeevp/observer-dvr/internal/logx"
	"github.com/alexeevp/observer-dvr/internal/notify"
	"github.com/alexeevp/observer-dvr/internal/records"
)

//go:embed static
var staticFS embed.FS

// secretMask is returned instead of stored secrets; posting it back keeps
// the stored value.
const secretMask = config.SecretMask

// Server is the web UI and API.
type Server struct {
	Cfg     *config.Store
	Cams    *camera.Manager
	Recs    *records.Store
	Notify  *notify.Notifier
	Logs    *logx.Buffer
	Log     *slog.Logger
	Version string
	Started time.Time

	loginMu sync.Mutex // serialises password checks
	fails   failWatch
}

// Handler builds the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	hashes := assetHashes(static)
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticHandler(static, hashes)))
	mux.Handle("GET /{$}", page(versionedPage(static, hashes, "index.html")))
	loginPage := page(versionedPage(static, hashes, "login.html"))
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.Get().Auth.User == "" {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		loginPage.ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)

	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/cameras", s.listCameras)
	mux.HandleFunc("POST /api/cameras", s.addCamera)
	mux.HandleFunc("DELETE /api/cameras/{id}", s.removeCamera)
	mux.HandleFunc("GET /api/cameras/{id}/snapshot", s.snapshot)
	mux.HandleFunc("PUT /api/cameras/{id}", s.updateCamera)
	mux.HandleFunc("PUT /api/cameras/{id}/monitoring", s.setMonitoring)
	mux.HandleFunc("GET /api/settings", s.getSettings)
	mux.HandleFunc("PUT /api/settings", s.putSettings)
	mux.HandleFunc("POST /api/notify/test", s.testNotify)
	mux.HandleFunc("GET /api/records", s.listRecords)
	mux.HandleFunc("GET /api/records/{id}", s.getRecord)
	mux.HandleFunc("DELETE /api/records/{id}", s.deleteRecord)
	mux.HandleFunc("GET /api/records/{id}/thumb", s.recordThumb)
	mux.HandleFunc("GET /api/records/{id}/frames/{name}", s.recordFrame)
	mux.HandleFunc("GET /api/logs", s.logs)

	return s.withAuth(securityHeaders(mux))
}

// assetHashes returns a short content hash for every embedded file.
func assetHashes(static fs.FS) map[string]string {
	hashes := map[string]string{}
	_ = fs.WalkDir(static, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if data, err := fs.ReadFile(static, p); err == nil {
				sum := sha256.Sum256(data)
				hashes[p] = hex.EncodeToString(sum[:3])[:5]
			}
		}
		return nil
	})
	return hashes
}

// versionedPage rewrites asset links in an HTML page to "/static/name?v=hash".
// A new build changes the URL of every modified file, so browsers can never
// keep running an old app.js or app.css, whatever they cached before.
func versionedPage(static fs.FS, hashes map[string]string, name string) []byte {
	data, err := fs.ReadFile(static, name)
	if err != nil {
		return []byte(name + " missing")
	}
	html := string(data)
	for name, h := range hashes {
		html = strings.ReplaceAll(html, `"/static/`+name+`"`, `"/static/`+name+`?v=`+h+`"`)
	}
	return []byte(html)
}

func page(html []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(html)
	})
}

// staticHandler serves embedded files. Versioned URLs (?v=hash) are cached
// for a year; unversioned ones are revalidated with an ETag on every use.
func staticHandler(static fs.FS, hashes map[string]string) http.Handler {
	fileServer := http.FileServer(http.FS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := hashes[strings.TrimPrefix(r.URL.Path, "/")]; ok {
			w.Header().Set("ETag", `"`+h+`"`)
			if r.URL.Query().Get("v") == h {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	return json.NewDecoder(r.Body).Decode(v)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	count, used := s.Recs.Usage()
	free, total := s.Recs.FreeBytes()
	// Space the archive may still grow by: the configured limit minus what
	// records already take, but never more than the disk actually has.
	limit := int64(s.Cfg.Get().Storage.MaxGB * (1 << 30))
	avail := max(limit-used, 0)
	if free >= 0 {
		avail = min(avail, free)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          s.Version,
		"auth":             s.Cfg.Get().Auth.User != "",
		"uptimeSec":        int(time.Since(s.Started).Seconds()),
		"records":          count,
		"recordsBytes":     used,
		"diskFree":         free,
		"recordsAvailable": avail,
		"recordsLimit":     limit,
		"diskTotal":        total,
		"minFPS":           config.MinFPS,
		"maxFPS":           config.MaxFPS,
		"minMotionPercent": config.MinMotionPercent,
		"maxMotionPercent": config.MaxMotionPercent,
		"maxZones":         config.MaxZones,
		"maxAnalysisFPS":   config.MaxAnalysisFPS,
	})
}

func (s *Server) listCameras(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Cams.List())
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	f, rec, ok := s.Cams.Snapshot(r.PathValue("id"))
	if !ok {
		http.Error(w, "no signal", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Time", strconv.FormatInt(f.Time.UnixMilli(), 10))
	if rec {
		w.Header().Set("X-Recording", "1")
	}
	_, _ = w.Write(f.JPEG)
}

func (s *Server) updateCamera(w http.ResponseWriter, r *http.Request) {
	var c config.Camera
	if err := readJSON(r, &c); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	info, err := s.Cams.Update(r.PathValue("id"), c)
	switch {
	case errors.Is(err, camera.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case err != nil:
		writeErr(w, http.StatusBadRequest, err)
	default:
		writeJSON(w, http.StatusOK, info)
	}
}

func (s *Server) addCamera(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title    string `json:"title"`
		URL      string `json:"url"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	info, err := s.Cams.AddNetwork(body.Title, body.URL, body.User, body.Password)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

func (s *Server) removeCamera(w http.ResponseWriter, r *http.Request) {
	err := s.Cams.Remove(r.PathValue("id"))
	switch {
	case errors.Is(err, camera.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, camera.ErrNotNetwork):
		writeErr(w, http.StatusBadRequest, err)
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) setMonitoring(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool `json:"enabled"`
		Detect  *bool `json:"detect"`
		Notify  *bool `json:"notify"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	info, err := s.Cams.SetMonitoring(r.PathValue("id"), body.Enabled, body.Detect, body.Notify)
	switch {
	case errors.Is(err, camera.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, info)
	}
}

type settingsView struct {
	AlertCooldownSec int             `json:"alertCooldownSec"`
	WebAccessAlerts  bool            `json:"webAccessAlerts"`
	Storage          config.Storage  `json:"storage"`
	Telegram         config.Telegram `json:"telegram"`
	Matrix           config.Matrix   `json:"matrix"`
	AuthUser         string          `json:"authUser"`
	AuthPassword     string          `json:"authPassword,omitempty"` // write-only
}

func mask(v string) string {
	if v == "" {
		return ""
	}
	return secretMask
}

func unmask(v, old string) string {
	if v == secretMask {
		return old
	}
	return v
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	c := s.Cfg.Get()
	v := settingsView{
		AlertCooldownSec: c.AlertCooldownSec,
		WebAccessAlerts:  c.WebAccessAlerts,
		Storage:          c.Storage,
		Telegram:         c.Telegram,
		Matrix:           c.Matrix,
		AuthUser:         c.Auth.User,
	}
	v.Telegram.Token = mask(v.Telegram.Token)
	v.Matrix.Password = mask(v.Matrix.Password)
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	var v settingsView
	if err := readJSON(r, &v); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if v.AuthUser == "" && v.AuthPassword != "" {
		writeErr(w, http.StatusBadRequest, errors.New("set a user name together with the password"))
		return
	}
	var hash string
	if v.AuthPassword != "" {
		if len(v.AuthPassword) < 6 {
			writeErr(w, http.StatusBadRequest, errors.New("password must be at least 6 characters"))
			return
		}
		h, err := config.HashPassword(v.AuthPassword)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		hash = h
	}
	old := s.Cfg.Get()
	if v.AuthUser != "" && hash == "" && old.Auth.PasswordHash == "" {
		writeErr(w, http.StatusBadRequest, errors.New("set a password for the new user"))
		return
	}
	err := s.Cfg.Update(func(c *config.Config) {
		c.AlertCooldownSec = v.AlertCooldownSec
		c.WebAccessAlerts = v.WebAccessAlerts
		c.Storage = v.Storage
		v.Telegram.Token = unmask(v.Telegram.Token, c.Telegram.Token)
		c.Telegram = v.Telegram
		v.Matrix.Password = unmask(v.Matrix.Password, c.Matrix.Password)
		c.Matrix = v.Matrix
		c.Auth.User = v.AuthUser
		if v.AuthUser == "" {
			c.Auth.PasswordHash = ""
		} else if hash != "" {
			c.Auth.PasswordHash = hash
		}
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	s.Log.Info("settings saved")
	// A new user name or password ends all sessions; keep the one that made
	// the change.
	if a := s.Cfg.Get().Auth; a.User != "" && (a.User != old.Auth.User || a.PasswordHash != old.Auth.PasswordHash) {
		setSession(w, r, a)
	}
	if v.AuthUser == "" && old.Auth.User != "" {
		s.Log.Warn("web authentication disabled")
	}
	s.getSettings(w, r)
}

func (s *Server) testNotify(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.Notify.Test(ctx); err != nil {
		s.Log.Error("test notification failed", "err", err)
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	s.Log.Info("test notification sent")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) listRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, _ := strconv.ParseInt(q.Get("from"), 10, 64)
	to, _ := strconv.ParseInt(q.Get("to"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 60
	}
	writeJSON(w, http.StatusOK, s.Recs.List(q.Get("camera"), from, to, limit))
}

func (s *Server) getRecord(w http.ResponseWriter, r *http.Request) {
	m, frames, err := s.Recs.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("record not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"meta": m, "frames": frames})
}

func (s *Server) deleteRecord(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Recs.Delete(id); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err)
		return
	}
	s.Log.Info("record deleted", "record", id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func serveJPEG(w http.ResponseWriter, path string, maxAge int) {
	data, err := os.ReadFile(path)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age="+strconv.Itoa(maxAge))
	_, _ = w.Write(data)
}

func (s *Server) recordThumb(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, err := s.Recs.ThumbPath(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(p); err != nil {
		// No thumbnail (e.g. the alert frame could not be decoded): use the first frame.
		_, frames, err := s.Recs.Get(id)
		if err != nil || len(frames) == 0 {
			http.NotFound(w, r)
			return
		}
		p, _ = s.Recs.FramePath(id, records.FrameName(frames[0]))
	}
	serveJPEG(w, p, 3600)
}

func (s *Server) recordFrame(w http.ResponseWriter, r *http.Request) {
	p, err := s.Recs.FramePath(r.PathValue("id"), r.PathValue("name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveJPEG(w, p, 86400)
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	writeJSON(w, http.StatusOK, s.Logs.Since(after, logx.ParseLevel(q.Get("level")), 1000))
}
