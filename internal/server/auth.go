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

// bcryptSlots caps concurrent password comparisons.
var bcryptSlots = make(chan struct{}, 4)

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
		target := "/login"
		if r.Method == http.MethodGet && r.URL.Path != "/" {
			target += "?next=" + url.QueryEscape(r.URL.RequestURI())
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	}
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "login", "Sign in", "", map[string]string{"Next": safeNext(r.URL.Query().Get("next"))})
}

// checkPassword compares a password with bounded concurrency (bcrypt is
// expensive).
func (s *Server) checkPassword(r *http.Request, hash, password string) bool {
	select {
	case bcryptSlots <- struct{}{}:
		defer func() { <-bcryptSlots }()
	case <-r.Context().Done():
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// startSession signs a just-created user in to an org.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, userID, orgID int64) error {
	token := secret.NewToken("")
	expires := time.Now().Add(sessionTTL)
	if err := s.store.CreateSession(r.Context(), secret.HashToken(token), userID, orgID, expires); err != nil {
		return err
	}
	s.setSessionCookie(w, token, expires)
	return nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: s.sessionCookieName(), Value: token, Path: "/", Expires: expires,
		HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

// clearSession ends the request's session and removes its cookie.
func (s *Server) clearSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(s.sessionCookieName()); err == nil {
		if err := s.store.DeleteSession(r.Context(), secret.HashToken(c.Value)); err != nil {
			slog.Error("ending session failed", "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: s.sessionCookieName(), Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	email := strings.TrimSpace(r.PostFormValue("email"))
	password := r.PostFormValue("password")
	next := safeNext(r.PostFormValue("next"))
	ip := s.clientIP(r)
	fail := func(msg string) {
		s.render(w, r, http.StatusUnauthorized, "login", "Sign in", "", map[string]string{"Error": msg, "Email": email, "Next": next})
	}
	// Count the attempt before hashing so a burst of parallel requests
	// cannot run more comparisons than the limit; success clears it.
	if !s.limiter.reserve(ip) {
		fail("Too many failed attempts. Try again in a few minutes.")
		return
	}
	// Bound concurrent bcrypt work so login floods cannot starve the server.
	select {
	case bcryptSlots <- struct{}{}:
		defer func() { <-bcryptSlots }()
	case <-r.Context().Done():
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
		slog.Warn("failed login", "ip", ip)
		fail("Invalid email or password.")
		return
	}
	org, err := s.store.DefaultOrg(r.Context(), u.ID)
	if errors.Is(err, store.ErrNotFound) {
		s.limiter.reset(ip)
		s.render(w, r, http.StatusForbidden, "login", "Sign in", "", map[string]string{"Email": email, "Next": next,
			"Error": "Your account is not in any org any more. Open an invite link and sign in there to join one."})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	token := secret.NewToken("")
	expires := time.Now().Add(sessionTTL)
	err = s.store.CreateSessionVerified(r.Context(), secret.HashToken(token), u.ID, org.ID, u.PasswordHash, expires)
	if errors.Is(err, store.ErrStaleCredentials) {
		fail("Invalid email or password.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setSessionCookie(w, token, expires)
	s.limiter.reset(ip)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		// The right-most entry of the last header line is the one our proxy
		// appended; everything before it is client-controlled.
		if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
			parts := strings.Split(vals[len(vals)-1], ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
				return ip
			}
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
	mu        sync.Mutex
	max       int
	window    time.Duration
	seen      map[string]*attempts
	lastSweep time.Time
}

type attempts struct {
	n     int
	reset time.Time
}

func newLoginLimiter(max int, window time.Duration) *loginLimiter {
	return &loginLimiter{max: max, window: window, seen: map[string]*attempts{}}
}

// reserve atomically counts an attempt and reports whether it is allowed.
func (l *loginLimiter) reserve(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	// Opportunistic cleanup keeps the map bounded by active attackers.
	if len(l.seen) > 10_000 && now.Sub(l.lastSweep) > time.Minute {
		l.lastSweep = now
		for k, a := range l.seen {
			if now.After(a.reset) {
				delete(l.seen, k)
			}
		}
	}
	// Hard cap under a distributed flood, checked on every call: forget
	// everything rather than grow without bound (bcryptSlots bounds CPU).
	if len(l.seen) > 100_000 {
		clear(l.seen)
	}
	a, ok := l.seen[ip]
	if !ok || now.After(a.reset) {
		a = &attempts{reset: now.Add(l.window)}
		l.seen[ip] = a
	}
	if a.n >= l.max {
		return false
	}
	a.n++
	return true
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
