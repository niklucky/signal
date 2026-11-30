package server_test

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
)

func newClient(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

var inviteRe = regexp.MustCompile(`https://signal\.test(/invite/sig_invite_[A-Za-z0-9_-]+)`)

// orgForm adds the org a form was rendered for.
func orgForm(org store.Org, v url.Values) url.Values {
	if v == nil {
		v = url.Values{}
	}
	v.Set("org", strconv.FormatInt(org.ID, 10))
	return v
}

func createInvite(t *testing.T, e *env, owner *http.Client, org store.Org, role string) string {
	t.Helper()
	_, page := postForm(t, owner, e.srv.URL+"/team/invites", orgForm(org, url.Values{"note": {"new person"}, "role": {role}}))
	m := inviteRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no invite link on the page")
	}
	return m[1]
}

func TestTeamAndInvites(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, org := e.user(t, "alice@example.com")
	bob, _ := e.user(t, "bob@example.com") // an existing account in another org

	// A check in alice's org, to see who can reach it.
	c, err := e.st.CreateCheck(ctx, store.Check{OrgID: org.ID, Name: "Shop", Type: check.TypeHTTP, Enabled: true,
		IntervalSeconds: 60, TimeoutMS: 5000, Config: check.HTTPConfig{Method: "GET", URL: "https://shop.example.com"}})
	if err != nil {
		t.Fatal(err)
	}

	// A new person signs up through an invite and lands in alice's org.
	link := createInvite(t, e, alice, org, "member")
	carol := newClient(t)
	code, page := get(t, carol, e.srv.URL+link)
	if code != 200 || !strings.Contains(page, "Join alice@example.com") {
		t.Fatalf("invite page: %d", code)
	}
	resp, page := postForm(t, carol, e.srv.URL+link+"/signup", url.Values{"email": {"carol@example.com"}, "password": {"carol password 1"}, "confirm": {"carol password 2"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(page, "do not match") {
		t.Fatalf("mismatched passwords accepted: %d", resp.StatusCode)
	}
	resp, _ = postForm(t, carol, e.srv.URL+link+"/signup", url.Values{"email": {"carol@example.com"}, "password": {"carol password 1"}, "confirm": {"carol password 1"}})
	if resp.Request.URL.Path != "/" {
		t.Fatalf("signup did not sign in: %s", resp.Request.URL)
	}
	if code, _ := get(t, carol, e.srv.URL+"/checks/"+itoa(c.ID)); code != 200 {
		t.Fatalf("new member cannot see the org's check: %d", code)
	}
	// The link is single-use.
	if code, _ := get(t, newClient(t), e.srv.URL+link); code != http.StatusNotFound {
		t.Fatalf("used invite still works: %d", code)
	}

	// Members cannot manage the team.
	resp, _ = postForm(t, carol, e.srv.URL+"/team/invites", orgForm(org, url.Values{"role": {"owner"}}))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member created an invite: %d", resp.StatusCode)
	}
	members, _ := e.st.ListMembers(ctx, org.ID)
	var carolID, aliceID int64
	for _, m := range members {
		switch m.Email {
		case "carol@example.com":
			carolID = m.UserID
		case "alice@example.com":
			aliceID = m.UserID
		}
	}
	resp, _ = postForm(t, carol, e.srv.URL+"/team/members/"+itoa(aliceID)+"/remove", orgForm(org, nil))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member removed the owner: %d", resp.StatusCode)
	}

	// An existing account joins with "Join as" and can switch orgs.
	link = createInvite(t, e, alice, org, "member")
	if _, page := get(t, bob, e.srv.URL+link); !strings.Contains(page, "Join as bob@example.com") {
		t.Fatal("signed-in user is not offered to join")
	}
	resp, _ = postForm(t, bob, e.srv.URL+link+"/accept", nil)
	if code, _ := get(t, bob, e.srv.URL+"/checks/"+itoa(c.ID)); code != 200 {
		t.Fatalf("bob did not switch into the org he joined: %d", code)
	}
	bobOrgs, _ := e.st.ListUserOrgs(ctx, func() int64 {
		u, _ := e.st.UserByEmail(ctx, "bob@example.com")
		return u.ID
	}())
	if len(bobOrgs) != 2 {
		t.Fatalf("bob's orgs: %+v", bobOrgs)
	}
	postForm(t, bob, e.srv.URL+"/orgs/"+itoa(bobOrgs[0].Org.ID)+"/switch", nil)
	if code, _ := get(t, bob, e.srv.URL+"/checks/"+itoa(c.ID)); code != http.StatusNotFound {
		t.Fatalf("after switching back bob still sees alice's check: %d", code)
	}
	// Switching to an org you are not in fails.
	if resp, _ := postForm(t, carol, e.srv.URL+"/orgs/"+itoa(bobOrgs[0].Org.ID)+"/switch", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("switch into a foreign org: %d", resp.StatusCode)
	}

	// The last owner can be neither demoted nor removed.
	postForm(t, alice, e.srv.URL+"/team/members/"+itoa(aliceID)+"/role", orgForm(org, url.Values{"role": {"member"}}))
	if m, _ := e.st.ListMembers(ctx, org.ID); m[0].Email != "alice@example.com" || m[0].Role != store.RoleOwner {
		t.Fatalf("last owner demoted: %+v", m)
	}
	// Promote carol, then alice may step down.
	postForm(t, alice, e.srv.URL+"/team/members/"+itoa(carolID)+"/role", orgForm(org, url.Values{"role": {"owner"}}))
	postForm(t, alice, e.srv.URL+"/team/members/"+itoa(aliceID)+"/role", orgForm(org, url.Values{"role": {"member"}}))
	if resp, _ := postForm(t, alice, e.srv.URL+"/team/invites", orgForm(org, nil)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("demoted owner still manages invites: %d", resp.StatusCode)
	}

	// Removing a member ends their sessions in the org at once.
	postForm(t, carol, e.srv.URL+"/team/members/"+itoa(aliceID)+"/remove", orgForm(org, nil))
	if resp, err := alice.Get(e.srv.URL + "/checks/" + itoa(c.ID)); err != nil || resp.Request.URL.Path != "/login" {
		t.Fatal("removed member still has access")
	} else {
		resp.Body.Close()
	}

	// Revoked invites stop working.
	link = createInvite(t, e, carol, org, "member")
	inv, _ := e.st.ListInvites(ctx, org.ID)
	postForm(t, carol, e.srv.URL+"/team/invites/"+itoa(inv[0].ID)+"/revoke", orgForm(org, nil))
	if code, _ := get(t, newClient(t), e.srv.URL+link); code != http.StatusNotFound {
		t.Fatalf("revoked invite works: %d", code)
	}
}

func TestPasswordChangeAndLoginNext(t *testing.T) {
	e := setup(t)
	alice, _ := e.user(t, "alice@example.com")
	other, _ := e.loginClient(t, "alice@example.com") // a second session

	resp, page := postForm(t, alice, e.srv.URL+"/settings/password", url.Values{"current": {"wrong password!"}, "new": {"new password 123"}, "confirm": {"new password 123"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(page, "Current password is wrong") {
		t.Fatalf("wrong current password: %d", resp.StatusCode)
	}
	postForm(t, alice, e.srv.URL+"/settings/password", url.Values{"current": {"correct horse battery"}, "new": {"new password 123"}, "confirm": {"new password 123"}})
	if code, _ := get(t, alice, e.srv.URL+"/settings"); code != 200 {
		t.Fatal("password change signed out the current session")
	}
	if resp, _ := other.Get(e.srv.URL + "/settings"); resp.Request.URL.Path != "/login" {
		t.Fatal("other session survived the password change")
	}

	// Signing in continues to a local page only.
	c := newClient(t)
	resp, _ = postForm(t, c, e.srv.URL+"/login", url.Values{"email": {"alice@example.com"}, "password": {"new password 123"}, "next": {"/settings"}})
	if resp.Request.URL.Path != "/settings" {
		t.Fatalf("next ignored: %s", resp.Request.URL)
	}
	c = newClient(t)
	resp, _ = postForm(t, c, e.srv.URL+"/login", url.Values{"email": {"alice@example.com"}, "password": {"new password 123"}, "next": {"//evil.example/x"}})
	if resp.Request.URL.Host != strings.TrimPrefix(e.srv.URL, "http://") || resp.Request.URL.Path != "/" {
		t.Fatalf("open redirect: %s", resp.Request.URL)
	}
	// A protected page redirects to login with next.
	resp, err := newClient(t).Get(e.srv.URL + "/team")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.Request.URL.Query().Get("next") != "/team" {
		t.Fatalf("login redirect lacks next: %s", resp.Request.URL)
	}
}

func TestSafeNext(t *testing.T) {
	for raw, want := range map[string]string{
		"/settings":            "/settings",
		"/checks/1?range=7d":   "/checks/1?range=7d",
		"/a/../../x":           "/x",
		"/./\\evil.com":        "/",
		"/../\\evil.com":       "/",
		"/%5Cevil.com":         "/",
		"//evil.com":           "/",
		"/%2F/evil.com":        "/evil.com",
		"https://evil.com/":    "/",
		"/\tevil":              "/",
		"evil.com":             "/",
		"/invite/sig_invite_x": "/invite/sig_invite_x",
	} {
		if got := server.SafeNext(raw); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestAccountEdgeCases(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, org := e.user(t, "alice@example.com")
	bob, _ := e.user(t, "bob@example.com")

	// Dan joins only through an invite; when alice removes him he belongs
	// to no org at all.
	link := createInvite(t, e, alice, org, "member")
	postForm(t, newClient(t), e.srv.URL+link+"/signup", url.Values{"email": {"dan@example.com"}, "password": {"correct horse battery"}, "confirm": {"correct horse battery"}})
	danUser, err := e.st.UserByEmail(ctx, "dan@example.com")
	if err != nil {
		t.Fatal(err)
	}
	postForm(t, alice, e.srv.URL+"/team/members/"+itoa(danUser.ID)+"/remove", orgForm(org, nil))
	if orgs, _ := e.st.ListUserOrgs(ctx, danUser.ID); len(orgs) != 0 {
		t.Fatalf("dan still in %+v", orgs)
	}
	// Bob joins alice's org too (for the owner tests below).
	link = createInvite(t, e, alice, org, "member")
	postForm(t, bob, e.srv.URL+link+"/accept", nil)
	bobUser, _ := e.st.UserByEmail(ctx, "bob@example.com")
	// Signing in explains instead of a 404...
	resp, page := postForm(t, newClient(t), e.srv.URL+"/login", url.Values{"email": {"dan@example.com"}, "password": {"correct horse battery"}})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(page, "not in any org") {
		t.Fatalf("org-less login: %d", resp.StatusCode)
	}
	// ...and a new invite lets him back in with his password.
	link = createInvite(t, e, alice, org, "member")
	_ = bob
	b2 := newClient(t)
	resp, _ = postForm(t, b2, e.srv.URL+link+"/signin", url.Values{"email": {"dan@example.com"}, "password": {"wrong password!!"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password on invite sign-in: %d", resp.StatusCode)
	}
	resp, _ = postForm(t, b2, e.srv.URL+link+"/signin", url.Values{"email": {"dan@example.com"}, "password": {"correct horse battery"}})
	if resp.Request.URL.Path != "/" {
		t.Fatalf("invite sign-in did not land in the org: %s", resp.Request.URL)
	}
	if orgs, _ := e.st.ListUserOrgs(ctx, danUser.ID); len(orgs) != 1 || orgs[0].Org.ID != org.ID {
		t.Fatalf("dan's orgs after rejoining: %+v", orgs)
	}

	// A form rendered for another org (switched in another tab) is refused.
	other := store.Org{ID: org.ID + 999}
	if resp, _ := postForm(t, alice, e.srv.URL+"/settings/org", orgForm(other, url.Values{"name": {"x"}})); resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale org form: %d", resp.StatusCode)
	}

	// Store level: a demoted actor can no longer act as owner; removing a
	// user of another org is not found.
	aliceUser, _ := e.st.UserByEmail(ctx, "alice@example.com")
	if err := e.st.SetMemberRole(ctx, org.ID, bobUser.ID, aliceUser.ID, store.RoleMember); err != store.ErrNotOwner {
		t.Fatalf("member acted as owner: %v", err)
	}
	if err := e.st.RemoveMember(ctx, org.ID, aliceUser.ID, aliceUser.ID+999); err != store.ErrNotFound {
		t.Fatalf("remove non-member: %v", err)
	}

	// Two owners demoting each other at once: one of them stays owner.
	e.st.SetMemberRole(ctx, org.ID, aliceUser.ID, bobUser.ID, store.RoleOwner)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, pair := range [][2]int64{{aliceUser.ID, bobUser.ID}, {bobUser.ID, aliceUser.ID}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = e.st.SetMemberRole(ctx, org.ID, pair[0], pair[1], store.RoleMember)
		}()
	}
	wg.Wait()
	owners := 0
	members, _ := e.st.ListMembers(ctx, org.ID)
	for _, m := range members {
		if m.Role == store.RoleOwner {
			owners++
		}
	}
	if owners != 1 {
		t.Fatalf("concurrent demotions left %d owners (%v)", owners, errs)
	}

	// Two parallel sign-ups on one invite: one account, one membership.
	raceToken := secret.NewToken(server.InviteTokenPrefix)
	if _, err := e.st.CreateInvite(ctx, org.ID, 0, "", store.RoleMember, secret.HashToken(raceToken), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	link = "/invite/" + raceToken
	var wins atomic.Int32
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			email := "racer" + strconv.Itoa(i) + "@example.com"
			resp, _ := postForm(t, newClient(t), e.srv.URL+link+"/signup", url.Values{"email": {email}, "password": {"racer password 1"}, "confirm": {"racer password 1"}})
			if resp.Request.URL.Path == "/" {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	_, err0 := e.st.UserByEmail(ctx, "racer0@example.com")
	_, err1 := e.st.UserByEmail(ctx, "racer1@example.com")
	if wins.Load() != 1 || (err0 == nil) == (err1 == nil) {
		t.Fatalf("parallel sign-ups: %d won, accounts %v %v", wins.Load(), err0, err1)
	}

	// An expired invite does not work.
	if _, err := e.st.CreateInvite(ctx, org.ID, 0, "", store.RoleMember, []byte("expired-hash"), time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.InviteByToken(ctx, []byte("expired-hash")); err != store.ErrInviteInvalid {
		t.Fatalf("expired invite: %v", err)
	}

	// Credentials: a session or password change verified against an old
	// password hash is refused.
	if err := e.st.ChangePassword(ctx, aliceUser.ID, "not-the-hash", "new", nil); err != store.ErrStaleCredentials {
		t.Fatalf("stale password change: %v", err)
	}
	if err := e.st.CreateSessionVerified(ctx, []byte("tok"), aliceUser.ID, org.ID, "not-the-hash", time.Now().Add(time.Hour)); err != store.ErrStaleCredentials {
		t.Fatalf("stale sign-in: %v", err)
	}

	// Current-password guesses are limited per account.
	var last int
	for range 11 {
		resp, _ := postForm(t, alice, e.srv.URL+"/settings/password", url.Values{"current": {"wrong guess 123"}, "new": {"x"}, "confirm": {"x"}})
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("password guesses not limited: %d", last)
	}
}

func TestInvitesOfFormerOwners(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, org := e.user(t, "alice@example.com")
	bob, _ := e.user(t, "bob@example.com")
	aliceUser, _ := e.st.UserByEmail(ctx, "alice@example.com")
	bobUser, _ := e.st.UserByEmail(ctx, "bob@example.com")

	// Bob becomes an owner of alice's org.
	link := createInvite(t, e, alice, org, "owner")
	postForm(t, bob, e.srv.URL+link+"/accept", nil)

	// Alice prepares an owner invite, then bob removes her: her invite
	// must not let her (or anyone) back in.
	stash := createInvite(t, e, alice, org, "owner")
	if err := e.st.RemoveMember(ctx, org.ID, bobUser.ID, aliceUser.ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, newClient(t), e.srv.URL+stash); code != http.StatusNotFound {
		t.Fatalf("a removed owner's invite still works: %d", code)
	}
	resp, _ := postForm(t, newClient(t), e.srv.URL+stash+"/signin", url.Values{"email": {"alice@example.com"}, "password": {"correct horse battery"}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("removed owner signed back in through her own invite: %d", resp.StatusCode)
	}

	// A demoted owner's open invites stop working as well.
	carol, _ := e.user(t, "carol@example.com")
	carolUser, _ := e.st.UserByEmail(ctx, "carol@example.com")
	postForm(t, carol, e.srv.URL+createInvite(t, e, bob, org, "owner")+"/accept", nil)
	carolOrgs, _ := e.st.ListUserOrgs(ctx, carolUser.ID)
	for _, o := range carolOrgs {
		if o.Org.ID == org.ID {
			postForm(t, carol, e.srv.URL+"/orgs/"+itoa(org.ID)+"/switch", nil)
		}
	}
	carolLink := createInvite(t, e, carol, org, "member")
	if err := e.st.SetMemberRole(ctx, org.ID, bobUser.ID, carolUser.ID, store.RoleMember); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, newClient(t), e.srv.URL+carolLink); code != http.StatusNotFound {
		t.Fatalf("a demoted owner's invite still works: %d", code)
	}

	// Invite responses (errors too) keep the link out of caches and
	// referrers, while same-origin posts keep their Origin header.
	resp, err := http.Get(e.srv.URL + "/invite/sig_invite_unknown")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Referrer-Policy") != "strict-origin" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("invite error headers: %v", resp.Header)
	}

	// Revoking and accepting the same invite at once never errors out. The
	// accepting user is the revoking owner, so both lock the same
	// membership row (the original deadlock).
	for range 20 {
		token := secret.NewToken(server.InviteTokenPrefix)
		inv, err := e.st.CreateInvite(ctx, org.ID, bobUser.ID, "", store.RoleMember, secret.HashToken(token), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var revokeErr, acceptErr error
		wg.Add(2)
		go func() { defer wg.Done(); revokeErr = e.st.RevokeInvite(ctx, org.ID, bobUser.ID, inv.ID) }()
		go func() { defer wg.Done(); _, acceptErr = e.st.AcceptInvite(ctx, secret.HashToken(token), bobUser.ID) }()
		wg.Wait()
		if (revokeErr != nil && revokeErr != store.ErrNotFound) || (acceptErr != nil && acceptErr != store.ErrInviteInvalid) {
			t.Fatalf("revoke/accept race: %v / %v", revokeErr, acceptErr)
		}
	}

	// Lock keys work for any bigint ID (CLI invite to a huge org ID: the
	// org does not exist, but the lock must not fail first).
	if _, err := e.st.CreateInvite(ctx, 3_000_000_000, 0, "", store.RoleMember, []byte("big"), time.Now().Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "foreign key") {
		t.Fatalf("huge org ID should fail only on the missing org: %v", err)
	}
}
