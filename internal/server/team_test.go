package server_test

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/store"
)

func newClient(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

var inviteRe = regexp.MustCompile(`https://signal\.test(/invite/sig_invite_[A-Za-z0-9_-]+)`)

func createInvite(t *testing.T, e *env, owner *http.Client, role string) string {
	t.Helper()
	_, page := postForm(t, owner, e.srv.URL+"/team/invites", url.Values{"note": {"new person"}, "role": {role}})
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
	link := createInvite(t, e, alice, "member")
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
	resp, _ = postForm(t, carol, e.srv.URL+"/team/invites", url.Values{"role": {"owner"}})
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
	resp, _ = postForm(t, carol, e.srv.URL+"/team/members/"+itoa(aliceID)+"/remove", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member removed the owner: %d", resp.StatusCode)
	}

	// An existing account joins with "Join as" and can switch orgs.
	link = createInvite(t, e, alice, "member")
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
	postForm(t, alice, e.srv.URL+"/team/members/"+itoa(aliceID)+"/role", url.Values{"role": {"member"}})
	if m, _ := e.st.ListMembers(ctx, org.ID); m[0].Email != "alice@example.com" || m[0].Role != store.RoleOwner {
		t.Fatalf("last owner demoted: %+v", m)
	}
	// Promote carol, then alice may step down.
	postForm(t, alice, e.srv.URL+"/team/members/"+itoa(carolID)+"/role", url.Values{"role": {"owner"}})
	postForm(t, alice, e.srv.URL+"/team/members/"+itoa(aliceID)+"/role", url.Values{"role": {"member"}})
	if resp, _ := postForm(t, alice, e.srv.URL+"/team/invites", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("demoted owner still manages invites: %d", resp.StatusCode)
	}

	// Removing a member ends their sessions in the org at once.
	postForm(t, carol, e.srv.URL+"/team/members/"+itoa(aliceID)+"/remove", nil)
	if resp, err := alice.Get(e.srv.URL + "/checks/" + itoa(c.ID)); err != nil || resp.Request.URL.Path != "/login" {
		t.Fatal("removed member still has access")
	} else {
		resp.Body.Close()
	}

	// Revoked invites stop working.
	link = createInvite(t, e, carol, "member")
	inv, _ := e.st.ListInvites(ctx, org.ID)
	postForm(t, carol, e.srv.URL+"/team/invites/"+itoa(inv[0].ID)+"/revoke", nil)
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
