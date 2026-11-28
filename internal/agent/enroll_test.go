package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCredentialsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.env")
	if err := WriteCredentials(path, "https://signal.example.com/", "sig_agent_abc", false); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("credentials mode %v, want 0600", st.Mode().Perm())
	}
	got, err := ReadCredentials(path)
	if err != nil || got["SIGNAL_SERVER_URL"] != "https://signal.example.com" || got["SIGNAL_AGENT_TOKEN"] != "sig_agent_abc" {
		t.Fatalf("round trip: %v %v", got, err)
	}
	if err := WriteCredentials(path, "https://x", "sig_agent_new", false); err == nil {
		t.Fatal("existing credentials overwritten without force")
	}
	if err := WriteCredentials(path, "https://x", "sig_agent_new", true); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("garbage line\n"), 0o600)
	if _, err := ReadCredentials(path); err == nil {
		t.Fatal("malformed file accepted")
	}
}

func TestEnrollClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/api/agent/v1/enroll" || req["token"] != "sig_enroll_ok" {
			http.Error(w, "invalid or expired enrollment token", http.StatusUnauthorized)
			return
		}
		tok := "sig_agent_abcdefghijklmnopqrstuvwxyz"
		if req["name"] == "evil" {
			tok = "sig_agent_abcdefghijklmnop\nSIGNAL_ALLOW_PRIVATE_TARGETS=true"
		}
		json.NewEncoder(w).Encode(Enrollment{AgentID: 7, AgentToken: tok, Name: req["name"], Region: "eu"})
	}))
	defer srv.Close()
	if _, err := Enroll(context.Background(), srv.URL, "sig_enroll_ok", "fra", "h", "test", false); err == nil {
		t.Fatal("http:// server must be refused without allowHTTP")
	}
	e, err := Enroll(context.Background(), srv.URL+"/", "sig_enroll_ok", "fra", "h", "test", true)
	if err != nil || e.AgentID != 7 || e.AgentToken != "sig_agent_abcdefghijklmnopqrstuvwxyz" || e.Name != "fra" {
		t.Fatalf("enroll: %+v %v", e, err)
	}
	if _, err := Enroll(context.Background(), srv.URL, "sig_enroll_bad", "", "h", "test", true); err == nil {
		t.Fatal("rejected token should fail")
	}
	if _, err := Enroll(context.Background(), srv.URL, "sig_enroll_ok", "evil", "h", "test", true); err == nil {
		t.Fatal("malformed agent token from the server accepted")
	}

	// A redirect must not replay the token anywhere.
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer other.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	if _, err := Enroll(context.Background(), redir.URL, "sig_enroll_ok", "", "h", "test", true); err == nil || leaked {
		t.Fatalf("redirect followed (err=%v, leaked=%v)", err, leaked)
	}
}

func TestStageCredentials(t *testing.T) {
	dir := t.TempDir()
	// A missing destination directory fails before any enrollment happens.
	if _, err := StageCredentials(filepath.Join(dir, "missing", "agent.env"), false); err == nil {
		t.Fatal("staging into a missing directory should fail")
	}
	path := filepath.Join(dir, "agent.env")
	w1, err := StageCredentials(path, false)
	if err != nil {
		t.Fatal(err)
	}
	// A concurrent enrollment for the same file fails before spending a token.
	if _, err := StageCredentials(path, false); err == nil {
		t.Fatal("concurrent staging should fail while the first holds the lock")
	}
	if err := w1.Commit("https://a", "sig_agent_1"); err != nil {
		t.Fatal(err)
	}
	got, _ := ReadCredentials(path)
	if got["SIGNAL_AGENT_TOKEN"] != "sig_agent_1" {
		t.Fatalf("credentials: %v", got)
	}
	if _, err := StageCredentials(path, false); err == nil {
		t.Fatal("existing credentials must not be staged over without force")
	}
	// Only the credentials and the (persistent) lock file remain.
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("staging files left behind: %d entries", len(entries))
	}
	// A dangling symlink at the destination is rejected up front.
	link := filepath.Join(dir, "dangling.env")
	os.Symlink(filepath.Join(dir, "nowhere"), link)
	if _, err := StageCredentials(link, false); err == nil {
		t.Fatal("dangling symlink accepted")
	}
}

func TestCredentialsRejectControlChars(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.env")
	if err := WriteCredentials(path, "https://x\nSIGNAL_ALLOW_PRIVATE_TARGETS=true", "sig_agent_abcdefghijklmnop", false); err == nil {
		t.Fatal("newline in server URL accepted")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("credentials written despite rejection")
	}
}
