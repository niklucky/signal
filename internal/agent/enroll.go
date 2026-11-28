package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultCredentialsFile is where the installer keeps the agent's
// credentials. It is read when SIGNAL_AGENT_TOKEN is not set.
const DefaultCredentialsFile = "/etc/signal-agent/agent.env"

// Enrollment is the server's reply to a successful enrollment.
type Enrollment struct {
	AgentID    int64  `json:"agent_id"`
	AgentToken string `json:"agent_token"`
	Name       string `json:"name"`
	Region     string `json:"region"`
}

// Enroll exchanges a one-time enrollment token for a permanent agent token.
func Enroll(ctx context.Context, serverURL, token, name, hostname, version string) (Enrollment, error) {
	var e Enrollment
	u, err := url.Parse(strings.TrimRight(serverURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return e, fmt.Errorf("invalid server URL %q", serverURL)
	}
	body, _ := json.Marshal(map[string]string{"token": token, "name": name, "hostname": hostname, "version": version})
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String()+"/api/agent/v1/enroll", bytes.NewReader(body))
	if err != nil {
		return e, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "signal-agent/"+version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return e, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return e, fmt.Errorf("enrollment failed: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e); err != nil {
		return e, fmt.Errorf("decoding enrollment response: %w", err)
	}
	if e.AgentToken == "" {
		return e, errors.New("server returned no agent token")
	}
	return e, nil
}

// WriteCredentials atomically writes the server URL and agent token to path
// with mode 0600. It refuses to replace an existing file unless force is set,
// so re-running an installer cannot silently orphan an enrolled agent.
func WriteCredentials(path, serverURL, token string, force bool) error {
	if !force {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%s already exists (use --force to replace it)", path)
		}
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".agent.env.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	content := "# Written by signal-agent enroll. Keep private.\n" +
		"SIGNAL_SERVER_URL=" + strings.TrimRight(serverURL, "/") + "\n" +
		"SIGNAL_AGENT_TOKEN=" + token + "\n"
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadCredentials parses a KEY=VALUE file. Blank lines and # comments are
// ignored; values are taken literally.
func ReadCredentials(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s: malformed line %q", path, line)
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out, sc.Err()
}
