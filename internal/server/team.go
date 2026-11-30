package server

import (
	"errors"
	"net/http"
	"net/url"
	"path"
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

// formOrgMatches checks that a Team/Settings form was rendered for the
// session's current org: switching orgs in another tab must not retarget
// an already open form. It reports the mismatch itself.
func (s *Server) formOrgMatches(w http.ResponseWriter, r *http.Request) bool {
	if r.PostFormValue("org") == strconv.FormatInt(sessionFrom(r.Context()).Org.ID, 10) {
		return true
	}
	s.renderError(w, r, http.StatusConflict, "You switched to another org since this page was opened. Reload it and try again.")
	return false
}

// ownerErr maps a lost owner role to 403 and other errors as usual.
func (s *Server) ownerErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotOwner) {
		s.renderError(w, r, http.StatusForbidden, "Only owners of this org can do that.")
		return
	}
	s.storeErr(w, r, err)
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
	if !s.formOrgMatches(w, r) {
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
		if errors.Is(err, store.ErrNotOwner) {
			s.ownerErr(w, r, err)
			return
		}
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
	if !s.formOrgMatches(w, r) {
		return
	}
	sess := sessionFrom(r.Context())
	if err := s.store.RevokeInvite(r.Context(), sess.Org.ID, sess.User.ID, id); err != nil {
		s.ownerErr(w, r, err)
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
	if !s.formOrgMatches(w, r) {
		return
	}
	sess := sessionFrom(r.Context())
	err := s.store.SetMemberRole(r.Context(), sess.Org.ID, sess.User.ID, uid, r.PostFormValue("role"))
	switch {
	case errors.Is(err, store.ErrLastOwner):
		s.setFlash(w, "Make someone else an owner first.")
	case err != nil:
		s.ownerErr(w, r, err)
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
	if !s.formOrgMatches(w, r) {
		return
	}
	sess := sessionFrom(r.Context())
	self := uid == sess.User.ID
	if !self && !sess.Owner() {
		s.renderError(w, r, http.StatusForbidden, "Only owners of this org can do that.")
		return
	}
	err := s.store.RemoveMember(r.Context(), sess.Org.ID, sess.User.ID, uid)
	switch {
	case errors.Is(err, store.ErrLastOwner):
		s.setFlash(w, "An org needs an owner: make someone else an owner first.")
		http.Redirect(w, r, "/team", http.StatusSeeOther)
		return
	case err != nil:
		s.ownerErr(w, r, err)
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
	// The same attempt limit as signing in, per account: a borrowed
	// session must not allow unlimited guesses.
	limitKey := "password:" + strconv.FormatInt(u.ID, 10)
	if !s.limiter.reserve(limitKey) {
		s.renderSettings(w, r, http.StatusTooManyRequests, "Too many attempts. Try again in a few minutes.")
		return
	}
	if !s.checkPassword(r, u.PasswordHash, r.PostFormValue("current")) {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, "Current password is wrong.")
		return
	}
	s.limiter.reset(limitKey)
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
	err = s.store.ChangePassword(r.Context(), u.ID, u.PasswordHash, hash, secret.HashToken(c.Value))
	if errors.Is(err, store.ErrStaleCredentials) {
		s.renderSettings(w, r, http.StatusConflict, "Your password was changed meanwhile. Try again.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "Password changed. Your other sessions were signed out.")
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) handleRenameOrg(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if !s.formOrgMatches(w, r) {
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" || len(name) > 100 {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, "Org name is required (max 100 characters).")
		return
	}
	sess := sessionFrom(r.Context())
	if err := s.store.RenameOrg(r.Context(), sess.Org.ID, sess.User.ID, name); err != nil {
		s.ownerErr(w, r, err)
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
	Error   string // sign-up form
	// SigninError belongs to the sign-in form.
	SigninError string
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
	s.render(w, r, status, "invite", "Join "+d.Invite.OrgName, "", d)
}

// inviteHeaders applies to every response of an invite route, errors
// included: the link is a credential, so it stays out of caches, and
// referrers carry only the origin (not "no-referrer": form posts must keep
// their Origin header, which cross-origin protection checks on plain HTTP).
func inviteHeaders(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "strict-origin")
		next(w, r)
	}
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

// handleInviteSignin signs an existing account in on the invite page and
// joins the invite's org with it. It also serves accounts that belong to
// no org any more (they cannot sign in elsewhere), and keeps the invite
// token out of login URLs.
func (s *Server) handleInviteSignin(w http.ResponseWriter, r *http.Request) {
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
	ip := s.clientIP(r)
	fail := func(status int, msg string) {
		d.SigninError = msg
		s.renderInvite(w, r, status, d)
	}
	if !s.limiter.reserve(ip) {
		fail(http.StatusTooManyRequests, "Too many failed attempts. Try again in a few minutes.")
		return
	}
	u, err := s.store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	hash := u.PasswordHash
	if err != nil {
		hash = string(dummyHash) // same work for unknown emails
	}
	if !s.checkPassword(r, hash, r.PostFormValue("password")) || u.ID == 0 {
		fail(http.StatusUnauthorized, "Invalid email or password.")
		return
	}
	sessionToken := secret.NewToken("")
	expires := time.Now().Add(sessionTTL)
	org, err := s.store.AcceptInviteVerified(r.Context(), secret.HashToken(token), u.ID, u.PasswordHash, secret.HashToken(sessionToken), expires)
	switch {
	case errors.Is(err, store.ErrInviteInvalid):
		s.renderError(w, r, http.StatusNotFound, err.Error())
		return
	case errors.Is(err, store.ErrStaleCredentials):
		fail(http.StatusUnauthorized, "Invalid email or password.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.limiter.reset(ip)
	s.setSessionCookie(w, sessionToken, expires)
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

// safeNext returns a local path to continue to after signing in. The check
// runs on the path as http.Redirect will send it (cleaned), and refuses
// backslashes and control characters, which browsers may read as another
// host ("/\\evil.com" is "//evil.com" to them).
func safeNext(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "\\") {
		return "/"
	}
	for _, c := range raw {
		if c < 0x20 || c == 0x7f {
			return "/"
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || strings.ContainsAny(u.Path, "\\") {
		return "/" // %5C decodes to a backslash too
	}
	for _, c := range u.Path {
		if c < 0x20 || c == 0x7f {
			return "/"
		}
	}
	clean := path.Clean(u.Path)
	if !strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "//") {
		return "/"
	}
	if strings.HasSuffix(u.Path, "/") && clean != "/" {
		clean += "/"
	}
	return (&url.URL{Path: clean, RawQuery: u.RawQuery}).String()
}
