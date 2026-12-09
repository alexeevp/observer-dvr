package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"observer/internal/config"
	"observer/internal/logx"
	"observer/internal/notify"
)

func TestAccessWatchVisit(t *testing.T) {
	var a accessWatch
	t0 := time.Now()
	if !a.visit("k", t0) {
		t.Fatal("first request must start a visit")
	}
	// Polling keeps the visit alive well past accessIdle.
	for i := 1; i <= 60; i++ {
		if a.visit("k", t0.Add(time.Duration(i)*time.Minute)) {
			t.Fatalf("request after %d min of polling started a new visit", i)
		}
	}
	if !a.visit("k", t0.Add(60*time.Minute+accessIdle)) {
		t.Fatal("request after accessIdle away must start a new visit")
	}
	if !a.visit("other", t0) {
		t.Fatal("another client must start its own visit")
	}
}

func TestAccessWatchFailure(t *testing.T) {
	var a accessWatch
	t0 := time.Now()
	if !a.failure("k", t0) {
		t.Fatal("first failure must alert")
	}
	// Constant guessing must not postpone the next alert forever.
	for i := 1; i < int(accessIdle/time.Minute); i++ {
		if a.failure("k", t0.Add(time.Duration(i)*time.Minute)) {
			t.Fatalf("failure after %d min alerted again", i)
		}
	}
	if !a.failure("k", t0.Add(accessIdle)) {
		t.Fatal("failure after accessIdle must alert again")
	}
}

func TestAccessWatchBounded(t *testing.T) {
	var a accessWatch
	t0 := time.Now()
	for i := 0; i < 3*maxAccessKeys; i++ {
		a.visit(strings.Repeat("x", i%50)+string(rune(i)), t0)
	}
	if len(a.seen) > maxAccessKeys {
		t.Fatalf("tracker holds %d keys, limit %d", len(a.seen), maxAccessKeys)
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

func TestWebAccessAlerts(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := config.HashPassword("secret1")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) { c.Auth = config.Auth{User: "admin", PasswordHash: hash} }); err != nil {
		t.Fatal(err)
	}
	buf := logx.NewBuffer(100)
	log := logx.New(&strings.Builder{}, buf, -8, false)
	s := &Server{Cfg: cfg, Log: log, Notify: notify.New(cfg.Get, log), authCache: map[[32]byte]string{}}
	h := s.withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	do := func(addr, user, pass string, creds bool) int {
		r := httptest.NewRequest("GET", "/api/status", nil)
		r.RemoteAddr = addr
		if creds {
			r.SetBasicAuth(user, pass)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}

	do("10.0.0.1:5000", "", "", false) // browser probing for the auth scheme
	if got := alertsIn(buf); len(got) != 0 {
		t.Fatalf("request without credentials alerted: %q", got)
	}
	for range 5 {
		if code := do("10.0.0.1:5000", "admin", "secret1", true); code != http.StatusOK {
			t.Fatalf("login: status %d", code)
		}
	}
	do("10.0.0.2:5000", "admin", "wrong", true)
	do("10.0.0.2:5001", "admin", "wrong2", true)
	do("10.0.0.3:5000", "root", "toor", true)

	got := alertsIn(buf)
	if len(got) != 3 {
		t.Fatalf("want 3 alerts, got %d: %q", len(got), got)
	}
	if !strings.Contains(got[0], "opened by admin from 10.0.0.1") {
		t.Errorf("visit alert: %q", got[0])
	}
	if !strings.Contains(got[1], `Failed web login as "admin" from 10.0.0.2`) {
		t.Errorf("failed login alert: %q", got[1])
	}
	if !strings.Contains(got[2], `"root" from 10.0.0.3`) {
		t.Errorf("unknown user alert: %q", got[2])
	}

	if err := cfg.Update(func(c *config.Config) { c.WebAccessAlerts = false }); err != nil {
		t.Fatal(err)
	}
	do("10.0.0.9:5000", "admin", "secret1", true)
	do("10.0.0.9:5000", "admin", "nope", true)
	if n := len(alertsIn(buf)); n != 3 {
		t.Fatalf("alerts sent while disabled: %d", n)
	}
}
