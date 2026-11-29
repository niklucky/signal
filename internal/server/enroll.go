package server

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/web"
)

// EnrollTokenPrefix marks enrollment tokens (distinct from agent tokens so
// one can never be used as the other).
const EnrollTokenPrefix = "sig_enroll_"

// Enrollment token limits.
const (
	maxEnrollUses   = 100
	defaultEnrollTT = 24 * time.Hour
)

var enrollTTLs = map[string]time.Duration{"1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}

// EnrollRequest is the body of POST /api/agent/v1/enroll.
type EnrollRequest struct {
	Token    string `json:"token"`
	Name     string `json:"name"`
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
}

// EnrollResponse returns the agent's permanent credential.
type EnrollResponse struct {
	AgentID    int64  `json:"agent_id"`
	AgentToken string `json:"agent_token"`
	Name       string `json:"name"`
	Region     string `json:"region"`
}

// cleanName keeps printable characters and bounds the length.
func cleanName(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(s))
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return s
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.enrollLimiter.reserve(ip) {
		http.Error(w, "too many enrollment attempts", http.StatusTooManyRequests)
		return
	}
	var req EnrollRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(req.Token, EnrollTokenPrefix) {
		http.Error(w, "invalid or expired enrollment token", http.StatusUnauthorized)
		return
	}
	hostname := cleanName(req.Hostname, 255)
	name := cleanName(req.Name, 100)
	if name == "" {
		name = cleanName(hostname, 100)
	}
	if name == "" {
		name = "agent"
	}
	token := secret.NewToken(AgentTokenPrefix)
	a, err := s.store.EnrollAgent(r.Context(), secret.HashToken(req.Token), name, hostname, cleanName(req.Version, 64), secret.HashToken(token))
	if errors.Is(err, store.ErrNotFound) {
		slog.Warn("rejected enrollment", "ip", ip)
		http.Error(w, "invalid or expired enrollment token", http.StatusUnauthorized)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.enrollLimiter.reset(ip)
	slog.Info("agent enrolled", "agent_id", a.ID, "name", a.Name, "region", a.Region, "shared", a.Shared())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(EnrollResponse{AgentID: a.ID, AgentToken: token, Name: a.Name, Region: a.Region})
}

func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Write(web.InstallScript)
}

// installAllowed reports whether the root install command may be shown.
func (s *Server) installAllowed() bool {
	return strings.HasPrefix(s.cfg.BaseURL, "https://") || s.cfg.AllowHTTPInstall
}

func (s *Server) handleCreateEnrollToken(w http.ResponseWriter, r *http.Request) {
	if !s.installAllowed() {
		s.setFlash(w, "The installer needs an https:// SIGNAL_BASE_URL: it is piped into a root shell. Use a manual agent token instead.")
		http.Redirect(w, r, "/agents", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	region, err := store.NormalizeRegion(r.PostFormValue("region"))
	if err != nil {
		s.setFlash(w, "Invalid region: "+err.Error())
		http.Redirect(w, r, "/agents", http.StatusSeeOther)
		return
	}
	uses, err := strconv.Atoi(r.PostFormValue("uses"))
	if err != nil || uses < 1 || uses > maxEnrollUses {
		s.setFlash(w, "Uses must be between 1 and 100.")
		http.Redirect(w, r, "/agents", http.StatusSeeOther)
		return
	}
	ttl, ok := enrollTTLs[r.PostFormValue("ttl")]
	if !ok {
		ttl = defaultEnrollTT
	}
	orgID := sessionFrom(r.Context()).Org.ID
	token := secret.NewToken(EnrollTokenPrefix)
	if _, err := s.store.CreateEnrollmentToken(r.Context(), &orgID, secret.HashToken(token), region, uses, time.Now().Add(ttl)); err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.renderAgents(w, r, agentsNotice{EnrollToken: token})
}

func (s *Server) handleDeleteEnrollToken(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.DeleteEnrollmentToken(r.Context(), sessionFrom(r.Context()).Org.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Enrollment token revoked.")
	http.Redirect(w, r, "/agents", http.StatusSeeOther)
}
