package server

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
)

// InviteTokenPrefix makes invite tokens recognizable.
const InviteTokenPrefix = "sig_invite_"

// inviteTTL is how long an invite link works.
const inviteTTL = 7 * 24 * time.Hour

// requireOwner allows only owners of the session's org.
func (s *Server) requireOwner(next http.HandlerFunc) http.HandlerFunc {
	return s.requireUser(func(w http.ResponseWriter, r *http.Request) {
		if !sessionFrom(r.Context()).Owner() {
			s.renderError(w, r, http.StatusForbidden, "Only owners of this org can do that.")
			return
		}
		next(w, r)
	})
}

type teamData struct {
	Members []store.Member
	Invites []store.Invite
	// InviteLink is shown once, right after creating an invite.
	InviteLink string
}

func (s *Server) handleTeam(w http.ResponseWriter, r *http.Request) {
	s.renderTeam(w, r, "")
}

func (s *Server) renderTeam(w http.ResponseWriter, r *http.Request, link string) {
	ctx := r.Context()
	sess := sessionFrom(ctx)
	members, err := s.store.ListMembers(ctx, sess.Org.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := teamData{Members: members, InviteLink: link}
	if sess.Owner() {
		if d.Invites, err = s.store.ListInvites(ctx, sess.Org.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store") // may show an invite link
	s.render(w, r, http.StatusOK, "team", "Team", "team", d)
}

func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	sess := sessionFrom(r.Context())
	role := r.PostFormValue("role")
	if role != store.RoleOwner {
		role = store.RoleMember
	}
	note := strings.TrimSpace(r.PostFormValue("note"))
	if len(note) > 200 {
		note = note[:200]
	}
	token := secret.NewToken(InviteTokenPrefix)
	if _, err := s.store.CreateInvite(r.Context(), sess.Org.ID, sess.User.ID, note, role, secret.HashToken(token), time.Now().Add(inviteTTL)); err != nil {
		s.setFlash(w, err.Error())
		http.Redirect(w, r, "/team", http.StatusSeeOther)
		return
	}
	s.renderTeam(w, r, s.cfg.BaseURL+"/invite/"+token)
}

func (s *Server) handleRevokeInvite(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.RevokeInvite(r.Context(), sessionFrom(r.Context()).Org.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Invite revoked.")
	http.Redirect(w, r, "/team", http.StatusSeeOther)
}

func memberID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("uid"), 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) handleSetRole(w http.ResponseWriter, r *http.Request) {
	uid, ok := memberID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	err := s.store.SetMemberRole(r.Context(), sessionFrom(r.Context()).Org.ID, uid, r.PostFormValue("role"))
	switch {
	case errors.Is(err, store.ErrLastOwner):
		s.setFlash(w, "Make someone else an owner first.")
	case err != nil:
		s.storeErr(w, r, err)
		return
	default:
		s.setFlash(w, "Role changed.")
	}
	http.Redirect(w, r, "/team", http.StatusSeeOther)
}

// handleRemoveMember removes a member (owners), or lets a member leave.
func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	uid, ok := memberID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	sess := sessionFrom(r.Context())
	self := uid == sess.User.ID
	if !self && !sess.Owner() {
		s.renderError(w, r, http.StatusForbidden, "Only owners of this org can do that.")
		return
	}
	err := s.store.RemoveMember(r.Context(), sess.Org.ID, uid)
	switch {
	case errors.Is(err, store.ErrLastOwner):
		s.setFlash(w, "An org needs an owner: make someone else an owner first.")
		http.Redirect(w, r, "/team", http.StatusSeeOther)
		return
	case err != nil:
		s.storeErr(w, r, err)
		return
	}
	if self {
		// This session belonged to the org just left: start over.
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.setFlash(w, "Member removed.")
	http.Redirect(w, r, "/team", http.StatusSeeOther)
}

// --- settings -----------------------------------------------------------------

type settingsData struct {
	Orgs  []store.UserOrg
	Error string
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, http.StatusOK, "")
}

func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, status int, msg string) {
	orgs, err := s.store.ListUserOrgs(r.Context(), sessionFrom(r.Context()).User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, "settings", "Settings", "settings", settingsData{Orgs: orgs, Error: msg})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	sess := sessionFrom(r.Context())
	u, err := s.store.UserByEmail(r.Context(), sess.User.Email)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !s.checkPassword(r, u.PasswordHash, r.PostFormValue("current")) {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, "Current password is wrong.")
		return
	}
	if r.PostFormValue("new") != r.PostFormValue("confirm") {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, "The new passwords do not match.")
		return
	}
	hash, err := HashPassword(r.PostFormValue("new"))
	if err != nil {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	c, _ := r.Cookie(s.sessionCookieName())
	if err := s.store.ChangePassword(r.Context(), u.ID, hash, secret.HashToken(c.Value)); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "Password changed. Your other sessions were signed out.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleRenameOrg(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" || len(name) > 100 {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, "Org name is required (max 100 characters).")
		return
	}
	if err := s.store.RenameOrg(r.Context(), sessionFrom(r.Context()).Org.ID, name); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "Org renamed.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleSwitchOrg(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	c, err := r.Cookie(s.sessionCookieName())
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err := s.store.SwitchSessionOrg(r.Context(), secret.HashToken(c.Value), sessionFrom(r.Context()).User.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// --- invite links ---------------------------------------------------------------

type inviteData struct {
	Invite store.Invite
	Token  string
	// Session is set when someone is signed in (they can join directly).
	Session *store.Session
	Email   string
	Error   string
}

// inviteToken reads and checks the token in /invite/{token}.
func inviteToken(r *http.Request) (string, bool) {
	t := r.PathValue("token")
	return t, strings.HasPrefix(t, InviteTokenPrefix) && len(t) < 128
}

// optionalSession returns the signed-in session, if any.
func (s *Server) optionalSession(r *http.Request) *store.Session {
	c, err := r.Cookie(s.sessionCookieName())
	if err != nil || c.Value == "" {
		return nil
	}
	sess, err := s.store.SessionByToken(r.Context(), secret.HashToken(c.Value))
	if err != nil {
		return nil
	}
	return &sess
}

func (s *Server) renderInvite(w http.ResponseWriter, r *http.Request, status int, d inviteData) {
	// The link is a credential: keep it out of caches and referrers.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.render(w, r, status, "invite", "Join "+d.Invite.OrgName, "", d)
}

func (s *Server) handleInvitePage(w http.ResponseWriter, r *http.Request) {
	token, ok := inviteToken(r)
	inv, err := s.store.InviteByToken(r.Context(), secret.HashToken(token))
	if !ok || err != nil {
		if err != nil && !errors.Is(err, store.ErrInviteInvalid) {
			s.serverError(w, r, err)
			return
		}
		s.renderError(w, r, http.StatusNotFound, store.ErrInviteInvalid.Error())
		return
	}
	s.renderInvite(w, r, http.StatusOK, inviteData{Invite: inv, Token: token, Session: s.optionalSession(r)})
}

// handleAcceptInvite joins the invite's org with the signed-in account.
func (s *Server) handleAcceptInvite(w http.ResponseWriter, r *http.Request) {
	token, ok := inviteToken(r)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, store.ErrInviteInvalid.Error())
		return
	}
	sess := sessionFrom(r.Context())
	org, err := s.store.AcceptInvite(r.Context(), secret.HashToken(token), sess.User.ID)
	if errors.Is(err, store.ErrInviteInvalid) {
		s.renderError(w, r, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if c, err := r.Cookie(s.sessionCookieName()); err == nil {
		if err := s.store.SwitchSessionOrg(r.Context(), secret.HashToken(c.Value), sess.User.ID, org.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.setFlash(w, "You joined "+org.Name+".")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleInviteSignup creates an account from an invite and signs it in.
func (s *Server) handleInviteSignup(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	token, ok := inviteToken(r)
	inv, err := s.store.InviteByToken(r.Context(), secret.HashToken(token))
	if !ok || err != nil {
		s.renderError(w, r, http.StatusNotFound, store.ErrInviteInvalid.Error())
		return
	}
	email := strings.TrimSpace(r.PostFormValue("email"))
	d := inviteData{Invite: inv, Token: token, Email: email}
	fail := func(msg string) {
		d.Error = msg
		s.renderInvite(w, r, http.StatusUnprocessableEntity, d)
	}
	if !s.enrollLimiter.reserve(s.clientIP(r)) {
		fail("Too many attempts. Try again in a few minutes.")
		return
	}
	if !validEmail(email) {
		fail("Enter a valid email address.")
		return
	}
	if r.PostFormValue("password") != r.PostFormValue("confirm") {
		fail("The passwords do not match.")
		return
	}
	hash, err := HashPassword(r.PostFormValue("password"))
	if err != nil {
		fail(err.Error())
		return
	}
	u, org, err := s.store.SignUpWithInvite(r.Context(), secret.HashToken(token), email, hash)
	switch {
	case errors.Is(err, store.ErrEmailTaken):
		fail("An account with this email exists: sign in, then open the invite link again.")
		return
	case errors.Is(err, store.ErrInviteInvalid):
		s.renderError(w, r, http.StatusNotFound, err.Error())
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	if err := s.startSession(w, r, u.ID, org.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "Welcome to "+org.Name+".")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func validEmail(e string) bool {
	at := strings.LastIndex(e, "@")
	return len(e) <= 254 && at > 0 && at < len(e)-1 && !strings.ContainsAny(e, " \t\r\n<>")
}

// safeNext returns a local path to continue to after signing in.
func safeNext(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return raw
}
