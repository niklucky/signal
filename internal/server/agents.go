package server

import (
	"net/http"
	"strings"

	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
)

// AgentTokenPrefix makes agent tokens recognizable (e.g. by secret scanners).
const AgentTokenPrefix = "sig_agent_"

// agentsNotice carries a token shown exactly once after creation.
type agentsNotice struct {
	AgentToken  string // manual agent (Docker)
	EnrollToken string // install script
}

type agentsData struct {
	Agents       []store.Agent
	EnrollTokens []store.EnrollmentToken
	Regions      []string
	Notice       agentsNotice
	BaseURL      string
	InstallOK    bool
	InsecureHTTP bool
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	s.renderAgents(w, r, agentsNotice{})
}

func (s *Server) renderAgents(w http.ResponseWriter, r *http.Request, notice agentsNotice) {
	ctx := r.Context()
	orgID := sessionFrom(ctx).Org.ID
	agents, err := s.store.ListAgents(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	tokens, err := s.store.ListEnrollmentTokens(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	regions, err := s.store.ListRegions(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "agents", "Agents", "agents", agentsData{
		Agents: agents, EnrollTokens: tokens, Regions: regions, Notice: notice, BaseURL: s.cfg.BaseURL,
		InstallOK: s.installAllowed(), InsecureHTTP: !strings.HasPrefix(s.cfg.BaseURL, "https://"),
	})
}

func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	region, err := store.NormalizeRegion(r.PostFormValue("region"))
	if name == "" || len(name) > 100 || err != nil {
		msg := "Agent name is required (max 100 characters)."
		if err != nil {
			msg = "Invalid region: " + err.Error()
		}
		s.setFlash(w, msg)
		http.Redirect(w, r, "/agents", http.StatusSeeOther)
		return
	}
	orgID := sessionFrom(r.Context()).Org.ID
	token := secret.NewToken(AgentTokenPrefix)
	if _, err := s.store.CreateAgent(r.Context(), &orgID, name, region, secret.HashToken(token)); err != nil {
		s.serverError(w, r, err)
		return
	}
	// Rendered directly (not redirected) so the token never sits in a URL or
	// cookie. Prevent caching of the page holding it.
	w.Header().Set("Cache-Control", "no-store")
	s.renderAgents(w, r, agentsNotice{AgentToken: token})
}

func (s *Server) handleDeleteAgent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.DeleteAgent(r.Context(), sessionFrom(r.Context()).Org.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Agent deleted.")
	http.Redirect(w, r, "/agents", http.StatusSeeOther)
}
