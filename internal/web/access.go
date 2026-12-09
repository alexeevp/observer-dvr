package web

import (
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"observer/internal/notify"
)

// accessIdle is how long a client must stay away before its next request
// counts as a new visit, and the minimum time between failed-login alerts
// from one address. The UI polls every second, so without it every request
// would be an alert.
const accessIdle = 30 * time.Minute

// maxAccessKeys bounds the tracker so a scan from many addresses cannot grow
// it without limit.
const maxAccessKeys = 1024

// accessWatch decides which web requests are worth an alert: the first request
// of a visit and failed logins.
type accessWatch struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// visit records a request from an authorised client and reports whether it
// starts a new visit. Every request extends the visit.
func (a *accessWatch) visit(key string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	last, ok := a.seen[key]
	a.put(key, now)
	return !ok || now.Sub(last) >= accessIdle
}

// failure reports whether a failed login should be alerted. Unlike visit, more
// failures do not extend the window, so a long password guessing run sends an
// alert every accessIdle instead of only once.
func (a *accessWatch) failure(key string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last, ok := a.seen[key]; ok && now.Sub(last) < accessIdle {
		return false
	}
	a.put(key, now)
	return true
}

func (a *accessWatch) put(key string, now time.Time) {
	if a.seen == nil {
		a.seen = map[string]time.Time{}
	}
	if len(a.seen) >= maxAccessKeys {
		for k, t := range a.seen {
			if now.Sub(t) >= accessIdle {
				delete(a.seen, k)
			}
		}
		if len(a.seen) >= maxAccessKeys {
			a.seen = map[string]time.Time{}
		}
	}
	a.seen[key] = now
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

// noteAccess alerts on the first request of a visit. user is empty when
// authentication is disabled.
func (s *Server) noteAccess(r *http.Request, user string) {
	if !s.Cfg.Get().WebAccessAlerts {
		return
	}
	now := time.Now()
	ip := clientIP(r)
	if !s.access.visit("ok|"+ip+"|"+user, now) {
		return
	}
	who := "without authentication"
	if user != "" {
		who = "by " + user
	}
	s.Notify.Send(notify.Alert{
		Time:   now,
		Camera: "web",
		Text: fmt.Sprintf("Web interface opened %s from %s at %s (%s)",
			who, ip, now.Format("2006-01-02 15:04:05"), userAgent(r)),
	})
}

// noteFailedLogin alerts on wrong credentials, at most once per accessIdle per
// address.
func (s *Server) noteFailedLogin(r *http.Request, user string) {
	if !s.Cfg.Get().WebAccessAlerts {
		return
	}
	now := time.Now()
	ip := clientIP(r)
	if !s.access.failure("fail|"+ip, now) {
		return
	}
	s.Notify.Send(notify.Alert{
		Time:   now,
		Camera: "web",
		Text: fmt.Sprintf("Failed web login as %q from %s at %s (%s)",
			user, ip, now.Format("2006-01-02 15:04:05"), userAgent(r)),
	})
}
