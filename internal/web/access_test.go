package web

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
	"github.com/alexeevp/observer-dvr/internal/logx"
	"github.com/alexeevp/observer-dvr/internal/notify"
)

func TestFailWatch(t *testing.T) {
	var f failWatch
	t0 := time.Now()
	if !f.alert("k", t0) {
		t.Fatal("first failure must alert")
	}
	// Constant guessing must not postpone the next alert forever.
	for i := 1; i < int(failedLoginAlertEvery/time.Minute); i++ {
		if f.alert("k", t0.Add(time.Duration(i)*time.Minute)) {
			t.Fatalf("failure after %d min alerted again", i)
		}
	}
	if !f.alert("k", t0.Add(failedLoginAlertEvery)) {
		t.Fatal("failure after the window must alert again")
	}
	if !f.alert("other", t0) {
		t.Fatal("another address must alert on its own")
	}
	for i := 0; i < 3*maxFailKeys; i++ {
		f.alert(string(rune(i+1000)), t0)
	}
	if len(f.last) > maxFailKeys {
		t.Fatalf("tracker holds %d keys, limit %d", len(f.last), maxFailKeys)
	}
}

func TestSessionValidation(t *testing.T) {
	a := config.Auth{User: "admin", PasswordHash: "h1", SessionKey: "00112233"}
	now := time.Now()
	req := func(v string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: v})
		return r
	}
	good := sessionValue(a, now.Add(sessionTTL))
	if !validSession(req(good), a, now) {
		t.Fatal("fresh session rejected")
	}
	if validSession(req(good), a, now.Add(sessionTTL)) {
		t.Fatal("session accepted after two weeks")
	}
	changed := a
	changed.PasswordHash = "h2"
	if validSession(req(good), changed, now) {
		t.Fatal("session survived a password change")
	}
	rekeyed := a
	rekeyed.SessionKey = "44556677"
	if validSession(req(good), rekeyed, now) {
		t.Fatal("session signed with another key accepted")
	}
	parts := strings.Split(good, ".")
	longer := parts[0] + ".9999999999." + parts[2]
	if validSession(req(longer), a, now) {
		t.Fatal("session with an extended expiry accepted")
	}
	if validSession(httptest.NewRequest("GET", "/", nil), a, now) {
		t.Fatal("request without a cookie accepted")
	}
}

// alertsIn returns the ALERT lines written to the log buffer.
func alertsIn(buf *logx.Buffer) []string {
	var out []string
	for _, e := range buf.Since(0, logx.LevelAlert, 100) {
		out = append(out, e.Message)
	}
	return out
}

func TestLoginFlow(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := config.HashPassword("secret1")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) { c.Auth.User, c.Auth.PasswordHash = "admin", hash }); err != nil {
		t.Fatal(err)
	}
	buf := logx.NewBuffer(100)
	log := logx.New(&strings.Builder{}, buf, -8, false)
	s := &Server{Cfg: cfg, Log: log, Notify: notify.New(cfg.Get, log)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {})
	h := s.withAuth(mux)

	serve := func(r *http.Request, addr string) *httptest.ResponseRecorder {
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	login := func(addr, user, pass string) *httptest.ResponseRecorder {
		body := `{"user":"` + user + `","password":"` + pass + `"}`
		return serve(httptest.NewRequest("POST", "/api/login", strings.NewReader(body)), addr)
	}

	if w := serve(httptest.NewRequest("GET", "/api/ping", nil), "10.0.0.1:1"); w.Code != http.StatusUnauthorized {
		t.Fatalf("API without session: status %d", w.Code)
	}
	if w := serve(httptest.NewRequest("GET", "/", nil), "10.0.0.1:1"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("page without session: status %d, location %q", w.Code, w.Header().Get("Location"))
	}

	w := login("10.0.0.1:1", "admin", "secret1")
	if w.Code != http.StatusOK {
		t.Fatalf("login: status %d %s", w.Code, w.Body)
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.MaxAge != int(sessionTTL.Seconds()) {
		t.Fatalf("session cookie: %+v", cookie)
	}
	// Using the session is not a login and sends no alerts.
	for range 5 {
		r := httptest.NewRequest("GET", "/api/ping", nil)
		r.AddCookie(cookie)
		if w := serve(r, "10.0.0.1:1"); w.Code != http.StatusOK {
			t.Fatalf("API with session: status %d", w.Code)
		}
	}

	login("10.0.0.2:1", "admin", "wrong")
	login("10.0.0.2:2", "admin", "wrong2") // same address: no second alert
	if w := login("10.0.0.3:1", "root", "secret1"); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong user name: status %d", w.Code)
	}

	got := alertsIn(buf)
	if len(got) != 3 {
		t.Fatalf("want 3 alerts, got %d: %q", len(got), got)
	}
	if !strings.Contains(got[0], "Web login by admin from 10.0.0.1") {
		t.Errorf("login alert: %q", got[0])
	}
	if !strings.Contains(got[1], `Failed web login as "admin" from 10.0.0.2`) {
		t.Errorf("failed login alert: %q", got[1])
	}
	if !strings.Contains(got[2], `"root" from 10.0.0.3`) {
		t.Errorf("unknown user alert: %q", got[2])
	}

	// A page of another origin cannot send state-changing requests.
	r := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{}`))
	r.Header.Set("Origin", "http://evil.example")
	if w := serve(r, "10.0.0.1:1"); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST: status %d", w.Code)
	}

	// Without authentication everything is open.
	if err := cfg.Update(func(c *config.Config) { c.Auth.User, c.Auth.PasswordHash = "", "" }); err != nil {
		t.Fatal(err)
	}
	if w := serve(httptest.NewRequest("GET", "/api/ping", nil), "10.0.0.8:1"); w.Code != http.StatusOK {
		t.Fatalf("open API: status %d", w.Code)
	}

	if err := cfg.Update(func(c *config.Config) {
		c.Auth.User, c.Auth.PasswordHash = "admin", hash
		c.WebAccessAlerts = false
	}); err != nil {
		t.Fatal(err)
	}
	login("10.0.0.9:1", "admin", "secret1")
	login("10.0.0.9:1", "admin", "nope")
	if n := len(alertsIn(buf)); n != 3 {
		t.Fatalf("alerts while disabled: %d", n)
	}
}

func TestSessionKeyPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	c1, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	k := c1.Get().Auth.SessionKey
	if len(k) != 64 || c2.Get().Auth.SessionKey != k {
		t.Fatalf("session key %q not kept across loads (%q)", k, c2.Get().Auth.SessionKey)
	}
}

func TestSecureRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header map[string]string
		tls    bool
		want   bool
	}{
		{name: "plain HTTP", want: false},
		{name: "direct TLS", tls: true, want: true},
		{name: "proxy https", header: map[string]string{"X-Forwarded-Proto": "https"}, want: true},
		{name: "proxy HTTPS upper case", header: map[string]string{"X-Forwarded-Proto": "HTTPS"}, want: true},
		{name: "proxy http", header: map[string]string{"X-Forwarded-Proto": "http"}, want: false},
		{name: "proxy chain uses the first value", header: map[string]string{"X-Forwarded-Proto": "https, http"}, want: true},
		{name: "proxy chain inner https", header: map[string]string{"X-Forwarded-Proto": "http, https"}, want: false},
		{name: "Forwarded https", header: map[string]string{"Forwarded": `for=192.0.2.1;proto=https;host=cams.example`}, want: true},
		{name: "Forwarded quoted", header: map[string]string{"Forwarded": `for="[2001:db8::1]";Proto="https"`}, want: true},
		{name: "Forwarded http", header: map[string]string{"Forwarded": "proto=http, proto=https"}, want: false},
		{name: "Forwarded without proto", header: map[string]string{"Forwarded": "for=192.0.2.1"}, want: false},
		{name: "X-Forwarded-Proto wins", header: map[string]string{"X-Forwarded-Proto": "http", "Forwarded": "proto=https"}, want: false},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		for k, v := range tc.header {
			r.Header.Set(k, v)
		}
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if got := secureRequest(r); got != tc.want {
			t.Errorf("%s: secureRequest = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Behind a TLS-terminating proxy the session cookie must be Secure, and
// logging out must clear it with the same attributes.
func TestSessionCookieSecureBehindProxy(t *testing.T) {
	a := config.Auth{User: "admin", PasswordHash: "h", SessionKey: "00"}
	for _, proto := range []string{"", "https"} {
		r := httptest.NewRequest("POST", "/api/login", nil)
		if proto != "" {
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		for name, set := range map[string]func(http.ResponseWriter){
			"login":  func(w http.ResponseWriter) { setSession(w, r, a) },
			"logout": func(w http.ResponseWriter) { clearSession(w, r) },
		} {
			w := httptest.NewRecorder()
			set(w)
			c := w.Result().Cookies()
			if len(c) != 1 {
				t.Fatalf("%s: %d cookies", name, len(c))
			}
			if want := proto == "https"; c[0].Secure != want {
				t.Errorf("%s with X-Forwarded-Proto %q: Secure = %v, want %v", name, proto, c[0].Secure, want)
			}
		}
	}
}
