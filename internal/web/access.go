package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
	"github.com/alexeevp/observer-dvr/internal/notify"
)

const (
	sessionCookie = "observer_session"
	sessionTTL    = 14 * 24 * time.Hour
)

// failedLoginAlertEvery is the minimum time between failed-login alerts from
// one address, so a password guessing run does not flood the messengers.
const failedLoginAlertEvery = 30 * time.Minute

// maxFailKeys bounds the failed-login tracker so attempts from many addresses
// cannot grow it without limit.
const maxFailKeys = 1024

// sessionMAC signs a session. The password hash is part of the signed data,
// so changing the user or the password ends every existing session.
func sessionMAC(a config.Auth, user string, exp int64) []byte {
	key, _ := hex.DecodeString(a.SessionKey)
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "%s\x00%d\x00%s", user, exp, a.PasswordHash)
	return m.Sum(nil)
}

// sessionValue returns the cookie value: base64(user).expiry.base64(mac).
func sessionValue(a config.Auth, exp time.Time) string {
	e := exp.Unix()
	return base64.RawURLEncoding.EncodeToString([]byte(a.User)) + "." +
		strconv.FormatInt(e, 10) + "." +
		base64.RawURLEncoding.EncodeToString(sessionMAC(a, a.User, e))
}

// validSession reports whether the request carries an unexpired session of
// the configured user.
func validSession(r *http.Request, a config.Auth, now time.Time) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return false
	}
	user, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || string(user) != a.User {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	mac, err := base64.RawURLEncoding.DecodeString(parts[2])
	return err == nil && hmac.Equal(mac, sessionMAC(a, a.User, exp))
}

func setSession(w http.ResponseWriter, r *http.Request, a config.Auth) {
	exp := time.Now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sessionValue(a, exp),
		Path:     "/",
		Expires:  exp,
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteLaxMode,
	})
}

// secureRequest reports whether the browser reached Observer over HTTPS:
// directly, or through a reverse proxy that terminates TLS and says so in
// X-Forwarded-Proto or Forwarded (RFC 7239). The headers are trusted from any
// client: a forged one can only mark the cookie Secure, after which the
// browser does not send it over plain HTTP, so it harms no one but the
// sender.
func secureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// Proxies append to the header, so the first value is the one the
	// outermost proxy, facing the browser, saw.
	if v := r.Header.Get("X-Forwarded-Proto"); v != "" {
		first, _, _ := strings.Cut(v, ",")
		return strings.EqualFold(strings.TrimSpace(first), "https")
	}
	if v := r.Header.Get("Forwarded"); v != "" {
		first, _, _ := strings.Cut(v, ",")
		for _, pair := range strings.Split(first, ";") {
			k, val, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if ok && strings.EqualFold(k, "proto") {
				return strings.EqualFold(strings.Trim(val, `"`), "https")
			}
		}
	}
	return false
}

// sameOrigin rejects state-changing requests sent by pages of other origins.
// SameSite=Lax does not cover other ports of the same host.
func sameOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true // not a browser cross-origin request
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

// publicPath reports whether a request is allowed without a session.
func publicPath(r *http.Request) bool {
	p := r.URL.Path
	return p == "/login" || p == "/api/login" || p == "/api/logout" || strings.HasPrefix(p, "/static/")
}

// withAuth requires a session when a user is configured. Pages redirect to
// the login form; API calls get 401.
func (s *Server) withAuth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		a := s.Cfg.Get().Auth
		if a.User == "" || publicPath(r) || validSession(r, a, time.Now()) {
			h.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		writeErr(w, http.StatusUnauthorized, errors.New("login required"))
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var v struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &v); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	a := s.Cfg.Get().Auth
	if a.User == "" {
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	// One PBKDF2 check at a time keeps password guessing from eating the CPU
	// the cameras need. The hash is checked even for a wrong user name, so the
	// response time does not tell which part was wrong.
	s.loginMu.Lock()
	passOK := config.CheckPassword(a.PasswordHash, v.Password)
	s.loginMu.Unlock()
	if subtle.ConstantTimeCompare([]byte(v.User), []byte(a.User)) != 1 || !passOK {
		s.Log.Warn("web login failed", "user", v.User, "remote", clientIP(r))
		s.noteFailedLogin(r, v.User)
		writeErr(w, http.StatusUnauthorized, errors.New("wrong user name or password"))
		return
	}
	setSession(w, r, a)
	s.Log.Info("web login", "user", a.User, "remote", clientIP(r))
	s.noteLogin(r, a.User)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	clearSession(w, r)
	writeJSON(w, http.StatusOK, map[string]any{})
}

// failWatch limits failed-login alerts per address.
type failWatch struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// alert reports whether a failed login from key should be alerted. More
// failures do not extend the window, so a long guessing run sends an alert
// every failedLoginAlertEvery instead of only once.
func (f *failWatch) alert(key string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.last[key]; ok && now.Sub(t) < failedLoginAlertEvery {
		return false
	}
	if f.last == nil || len(f.last) >= maxFailKeys {
		for k, t := range f.last {
			if now.Sub(t) >= failedLoginAlertEvery {
				delete(f.last, k)
			}
		}
		if f.last == nil || len(f.last) >= maxFailKeys {
			f.last = map[string]time.Time{}
		}
	}
	f.last[key] = now
	return true
}

// clientIP returns the address of the direct peer. Forwarding headers are
// ignored: Observer is reached directly, and they can be forged.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func userAgent(r *http.Request) string {
	ua := r.UserAgent()
	if ua == "" {
		return "unknown client"
	}
	if r := []rune(ua); len(r) > 120 {
		ua = string(r[:120]) + "…"
	}
	return ua
}

// noteLogin alerts on a successful password login.
func (s *Server) noteLogin(r *http.Request, user string) {
	if !s.Cfg.Get().WebAccessAlerts {
		return
	}
	now := time.Now()
	s.Notify.Send(notify.Alert{
		Time:   now,
		Camera: "web",
		Text: fmt.Sprintf("Web login by %s from %s at %s (%s)",
			user, clientIP(r), now.Format("2006-01-02 15:04:05"), userAgent(r)),
	})
}

// noteFailedLogin alerts on wrong credentials, at most once per
// failedLoginAlertEvery per address.
func (s *Server) noteFailedLogin(r *http.Request, user string) {
	if !s.Cfg.Get().WebAccessAlerts {
		return
	}
	now := time.Now()
	ip := clientIP(r)
	if !s.fails.alert(ip, now) {
		return
	}
	s.Notify.Send(notify.Alert{
		Time:   now,
		Camera: "web",
		Text: fmt.Sprintf("Failed web login as %q from %s at %s (%s)",
			user, ip, now.Format("2006-01-02 15:04:05"), userAgent(r)),
	})
}
