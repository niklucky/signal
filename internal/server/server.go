// Package server is the control plane: web UI, agent API and background jobs.
package server

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/niklucky/signal/internal/alert"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/web"
)

// Config configures the server.
type Config struct {
	// BaseURL is the public URL, used in instructions shown to users.
	BaseURL string
	// CookieSecure marks session cookies Secure. Disable only for plain-HTTP
	// local development.
	CookieSecure bool
	// TrustProxy uses the right-most X-Forwarded-For entry as the client IP.
	// Enable only behind a reverse proxy that sets it.
	TrustProxy bool
	// AllowHTTPInstall shows the root install command even when BaseURL is
	// plain http. Development only: the script would be piped into a root
	// shell without transport security.
	AllowHTTPInstall bool
	RetentionDays    int
	// RollupRetentionDays keeps hourly rollups (used for long chart ranges).
	RollupRetentionDays int
	Version             string
	// AllowPrivateWebhooks lets webhooks reach private and loopback
	// addresses. Off by default: webhooks are sent from the server, next to
	// its database.
	AllowPrivateWebhooks bool
	// TelegramAPI overrides the Telegram Bot API base URL (tests).
	TelegramAPI string
}

// Server serves the UI and the agent API.
type Server struct {
	cfg           Config
	store         *store.Store
	box           *secret.Box
	pages         map[string]*template.Template
	limiter       *loginLimiter
	enrollLimiter *loginLimiter
	sender        *alert.Sender
}

// New builds a server and parses templates.
func New(cfg Config, st *store.Store, box *secret.Box) (*Server, error) {
	s := &Server{cfg: cfg, store: st, box: box,
		limiter:       newLoginLimiter(10, 15*time.Minute),
		enrollLimiter: newLoginLimiter(20, 15*time.Minute),
		sender:        alert.NewSender(cfg.AllowPrivateWebhooks)}
	if cfg.TelegramAPI != "" {
		s.sender.TelegramAPI = strings.TrimRight(cfg.TelegramAPI, "/")
	}
	if err := s.parseTemplates(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Server) parseTemplates() error {
	s.pages = map[string]*template.Template{}
	names, err := fs.Glob(web.Templates, "templates/*.html")
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasSuffix(name, "/layout.html") {
			continue
		}
		t, err := template.New("layout").Funcs(templateFuncs).ParseFS(web.Templates, "templates/layout.html", name)
		if err != nil {
			return fmt.Errorf("parsing %s: %w", name, err)
		}
		page := strings.TrimSuffix(strings.TrimPrefix(name, "templates/"), ".html")
		s.pages[page] = t
	}
	return nil
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheStatic(http.FileServerFS(web.Static))))

	// Agent API: bearer-token auth, no cookies.
	mux.HandleFunc("GET /api/agent/v1/checks", s.agentAuth(s.handleAgentChecks))
	mux.HandleFunc("POST /api/agent/v1/results", s.agentAuth(s.handleAgentResults))
	mux.HandleFunc("POST /api/agent/v1/enroll", s.handleEnroll)
	mux.HandleFunc("GET /install-agent.sh", s.handleInstallScript)

	// UI.
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)

	mux.HandleFunc("GET /{$}", s.requireUser(s.handleDashboard))
	mux.HandleFunc("GET /checks/rows", s.requireUser(s.handleDashboardRows))
	mux.HandleFunc("GET /checks/new", s.requireUser(s.handleNewCheck))
	mux.HandleFunc("POST /checks", s.requireUser(s.handleCreateCheck))
	mux.HandleFunc("GET /checks/{id}", s.requireUser(s.handleCheckDetail))
	mux.HandleFunc("GET /checks/{id}/edit", s.requireUser(s.handleEditCheck))
	mux.HandleFunc("POST /checks/{id}", s.requireUser(s.handleUpdateCheck))
	mux.HandleFunc("POST /checks/{id}/project", s.requireUser(s.handleSetCheckProject))
	mux.HandleFunc("POST /checks/{id}/toggle", s.requireUser(s.handleToggleCheck))
	mux.HandleFunc("POST /checks/{id}/delete", s.requireUser(s.handleDeleteCheck))
	mux.HandleFunc("GET /checks/{id}/series.json", s.requireUser(s.handleCheckSeries))
	mux.HandleFunc("GET /checks/{id}/results/{rid}", s.requireUser(s.handleResultArtifacts))
	mux.HandleFunc("GET /checks/{id}/results/{rid}/screenshot.jpg", s.requireUser(s.handleScreenshot))

	mux.HandleFunc("GET /projects/new", s.requireUser(s.handleNewProject))
	mux.HandleFunc("POST /projects", s.requireUser(s.handleSaveProject))
	mux.HandleFunc("GET /projects/{id}/edit", s.requireUser(s.handleEditProject))
	mux.HandleFunc("POST /projects/{id}", s.requireUser(s.handleSaveProject))
	mux.HandleFunc("POST /projects/{id}/delete", s.requireUser(s.handleDeleteProject))

	mux.HandleFunc("GET /alerts", s.requireUser(s.handleAlerts))
	mux.HandleFunc("GET /alerts/channels/new", s.requireUser(s.handleNewChannel))
	mux.HandleFunc("POST /alerts/channels", s.requireUser(s.handleCreateChannel))
	mux.HandleFunc("GET /alerts/channels/{id}", s.requireUser(s.handleEditChannel))
	mux.HandleFunc("POST /alerts/channels/{id}", s.requireUser(s.handleUpdateChannel))
	mux.HandleFunc("POST /alerts/channels/{id}/delete", s.requireUser(s.handleDeleteChannel))
	mux.HandleFunc("POST /alerts/channels/{id}/test", s.requireUser(s.handleTestChannel))
	mux.HandleFunc("POST /alerts/channels/{id}/chats", s.requireUser(s.handleFindChats))
	mux.HandleFunc("POST /incidents/{id}/close", s.requireUser(s.handleCloseIncident))

	mux.HandleFunc("GET /team", s.requireUser(s.handleTeam))
	mux.HandleFunc("POST /team/invites", s.requireOwner(s.handleCreateInvite))
	mux.HandleFunc("POST /team/invites/{id}/revoke", s.requireOwner(s.handleRevokeInvite))
	mux.HandleFunc("POST /team/members/{uid}/role", s.requireOwner(s.handleSetRole))
	mux.HandleFunc("POST /team/members/{uid}/remove", s.requireUser(s.handleRemoveMember))
	mux.HandleFunc("GET /settings", s.requireUser(s.handleSettings))
	mux.HandleFunc("POST /settings/password", s.requireUser(s.handleChangePassword))
	mux.HandleFunc("POST /settings/org", s.requireOwner(s.handleRenameOrg))
	mux.HandleFunc("POST /orgs/{id}/switch", s.requireUser(s.handleSwitchOrg))
	mux.HandleFunc("GET /invite/{token}", inviteHeaders(s.handleInvitePage))
	mux.HandleFunc("POST /invite/{token}/accept", inviteHeaders(s.requireUser(s.handleAcceptInvite)))
	mux.HandleFunc("POST /invite/{token}/signup", inviteHeaders(s.handleInviteSignup))
	mux.HandleFunc("POST /invite/{token}/signin", inviteHeaders(s.handleInviteSignin))

	mux.HandleFunc("GET /agents", s.requireUser(s.handleAgents))
	mux.HandleFunc("POST /agents", s.requireUser(s.handleCreateAgent))
	mux.HandleFunc("POST /agents/{id}/delete", s.requireUser(s.handleDeleteAgent))
	mux.HandleFunc("POST /agents/enroll-tokens", s.requireUser(s.handleCreateEnrollToken))
	mux.HandleFunc("POST /agents/enroll-tokens/{id}/delete", s.requireUser(s.handleDeleteEnrollToken))

	// Rejects cross-origin state-changing browser requests (CSRF) using
	// Sec-Fetch-Site/Origin. Agent requests carry neither header and pass.
	csrf := http.NewCrossOriginProtection()
	return recoverer(logRequests(securityHeaders(csrf.Handler(mux))))
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

// pageData is passed to every page template.
type pageData struct {
	Title   string
	Nav     string
	Session *store.Session
	Flash   string
	Version string
	Data    any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, page, title, nav string, data any) {
	t, ok := s.pages[page]
	if !ok {
		s.serverError(w, r, fmt.Errorf("unknown page %q", page))
		return
	}
	pd := pageData{Title: title, Nav: nav, Session: sessionFrom(r.Context()), Version: s.cfg.Version, Data: data, Flash: s.takeFlash(w, r)}
	var buf strings.Builder
	if err := t.ExecuteTemplate(&buf, "layout", pd); err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write([]byte(buf.String()))
}

// renderPartial executes a named template from a page without the layout.
func (s *Server) renderPartial(w http.ResponseWriter, r *http.Request, page, name string, data any) {
	var buf strings.Builder
	if err := s.pages[page].ExecuteTemplate(&buf, name, data); err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(buf.String()))
}

func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int, title, msg string) {
	s.render(w, r, status, "error", title, "", map[string]string{"Title": title, "Message": msg})
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	title := http.StatusText(status)
	s.errorPage(w, r, status, title, msg)
}

// logPath is a request path safe to log: invite links are credentials.
func logPath(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/invite/") {
		return "/invite/<redacted>"
	}
	return r.URL.Path
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound, "Not found", "This page does not exist or you do not have access to it.")
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("request failed", "method", r.Method, "path", logPath(r), "err", err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// storeErr maps store errors to responses.
func (s *Server) storeErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	s.serverError(w, r, err)
}

const flashCookie = "signal_flash"

// setFlash stores a one-time message shown on the next page.
func (s *Server) setFlash(w http.ResponseWriter, msg string) {
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: urlEncode(msg), Path: "/", HttpOnly: true,
		Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: 60})
}

func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return ""
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.cfg.CookieSecure})
	return urlDecode(c.Value)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func cacheStatic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if strings.HasPrefix(r.URL.Path, "/static/") || r.URL.Path == "/healthz" {
			return
		}
		slog.Debug("request", "method", r.Method, "path", logPath(r), "status", rec.status, "dur", time.Since(start))
	})
}

func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error("panic", "path", logPath(r), "panic", v, "stack", string(debug.Stack()))
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
