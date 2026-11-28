package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
)

const sessionTTL = 30 * 24 * time.Hour

type ctxKey int

const (
	sessionKey ctxKey = iota
	agentKey
)

func sessionFrom(ctx context.Context) *store.Session {
	s, _ := ctx.Value(sessionKey).(*store.Session)
	return s
}

func agentFrom(ctx context.Context) store.Agent {
	a, _ := ctx.Value(agentKey).(store.Agent)
	return a
}

// sessionCookieName uses the __Host- prefix when cookies are Secure, which
// binds the cookie to this exact host and path.
func (s *Server) sessionCookieName() string {
	if s.cfg.CookieSecure {
		return "__Host-signal_session"
	}
	return "signal_session"
}

// HashPassword hashes a password for storage.
func HashPassword(pw string) (string, error) {
	if len(pw) < 10 {
		return "", errors.New("password must be at least 10 characters")
	}
	if len(pw) > 72 {
		return "", errors.New("password must be at most 72 bytes")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	return string(h), err
}

// dummyHash is compared against when the email is unknown so that response
// time does not reveal which emails exist.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("signal-timing-equalizer"), 12)

func (s *Server) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(s.sessionCookieName())
		if err == nil && c.Value != "" {
			sess, err := s.store.SessionByToken(r.Context(), secret.HashToken(c.Value))
			if err == nil {
				next(w, r.WithContext(context.WithValue(r.Context(), sessionKey, &sess)))
				return
			}
			if !errors.Is(err, store.ErrNotFound) {
				s.serverError(w, r, err)
				return
			}
		}
		if r.Header.Get("HX-Request") == "true" {
			w.Header().Set("HX-Redirect", "/login")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "login", "Sign in", "", map[string]string{})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	email := strings.TrimSpace(r.PostFormValue("email"))
	password := r.PostFormValue("password")
	ip := s.clientIP(r)
	fail := func(msg string) {
		s.render(w, r, http.StatusUnauthorized, "login", "Sign in", "", map[string]string{"Error": msg, "Email": email})
	}
	if !s.limiter.allow(ip) {
		fail("Too many failed attempts. Try again in a few minutes.")
		return
	}

	u, err := s.store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	hash := []byte(u.PasswordHash)
	if err != nil {
		hash = dummyHash
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil || u.ID == 0 {
		s.limiter.fail(ip)
		slog.Warn("failed login", "ip", ip)
		fail("Invalid email or password.")
		return
	}
	org, err := s.store.DefaultOrg(r.Context(), u.ID)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	token := secret.NewToken("")
	expires := time.Now().Add(sessionTTL)
	if err := s.store.CreateSession(r.Context(), secret.HashToken(token), u.ID, org.ID, expires); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.limiter.reset(ip)
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(), Value: token, Path: "/", Expires: expires,
		HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(s.sessionCookieName()); err == nil {
		if err := s.store.DeleteSession(r.Context(), secret.HashToken(c.Value)); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: s.sessionCookieName(), Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// loginLimiter allows a fixed number of failed logins per IP per window.
type loginLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	seen   map[string]*attempts
}

type attempts struct {
	n     int
	reset time.Time
}

func newLoginLimiter(max int, window time.Duration) *loginLimiter {
	return &loginLimiter{max: max, window: window, seen: map[string]*attempts{}}
}

func (l *loginLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.seen[ip]
	if !ok || time.Now().After(a.reset) {
		return true
	}
	return a.n < l.max
}

func (l *loginLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	// Opportunistic cleanup keeps the map bounded by active attackers.
	if len(l.seen) > 10_000 {
		for k, a := range l.seen {
			if now.After(a.reset) {
				delete(l.seen, k)
			}
		}
	}
	a, ok := l.seen[ip]
	if !ok || now.After(a.reset) {
		a = &attempts{reset: now.Add(l.window)}
		l.seen[ip] = a
	}
	a.n++
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.seen, ip)
	l.mu.Unlock()
}

func urlEncode(s string) string { return url.QueryEscape(s) }
func urlDecode(s string) string {
	v, err := url.QueryUnescape(s)
	if err != nil {
		return ""
	}
	return v
}
