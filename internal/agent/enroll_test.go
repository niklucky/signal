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
		json.NewEncoder(w).Encode(Enrollment{AgentID: 7, AgentToken: "sig_agent_x", Name: req["name"], Region: "eu"})
	}))
	defer srv.Close()
	e, err := Enroll(context.Background(), srv.URL+"/", "sig_enroll_ok", "fra", "h", "test")
	if err != nil || e.AgentID != 7 || e.AgentToken != "sig_agent_x" || e.Name != "fra" {
		t.Fatalf("enroll: %+v %v", e, err)
	}
	if _, err := Enroll(context.Background(), srv.URL, "sig_enroll_bad", "", "h", "test"); err == nil {
		t.Fatal("rejected token should fail")
	}
}
