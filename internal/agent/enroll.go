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
	"regexp"
	"strings"
	"time"
	"unicode"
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

var agentTokenRe = regexp.MustCompile(`^sig_agent_[A-Za-z0-9_-]{16,128}$`)

// enrollClient never follows redirects: a 307/308 would replay the body,
// including the token, to wherever the redirect points.
var enrollClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("enrollment request was redirected; refusing to resend the token")
	},
}

// Enroll exchanges a one-time enrollment token for a permanent agent token.
// The server URL must use https unless allowHTTP is set (development).
func Enroll(ctx context.Context, serverURL, token, name, hostname, version string, allowHTTP bool) (Enrollment, error) {
	var e Enrollment
	u, err := url.Parse(strings.TrimRight(serverURL, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(allowHTTP && u.Scheme == "http")) {
		return e, fmt.Errorf("invalid server URL %q: https:// is required", serverURL)
	}
	body, _ := json.Marshal(map[string]string{"token": token, "name": name, "hostname": hostname, "version": version})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String()+"/api/agent/v1/enroll", bytes.NewReader(body))
	if err != nil {
		return e, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "signal-agent/"+version)
	resp, err := enrollClient.Do(req)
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
	if !agentTokenRe.MatchString(e.AgentToken) {
		return e, errors.New("server returned a malformed agent token")
	}
	return e, nil
}

// CredentialsWriter stages a credentials file so that problems with the
// destination surface before an enrollment token is spent.
type CredentialsWriter struct {
	path  string
	force bool
	tmp   *os.File
	lock  *os.File
}

// StageCredentials claims the destination and creates a private (0600)
// temporary file next to it. It holds an exclusive lock on "<path>.lock"
// until Commit or Abort, so concurrent enrollments for the same file fail
// before either spends a token. Call Commit after enrolling, or Abort.
func StageCredentials(path string, force bool) (*CredentialsWriter, error) {
	lockPath := path + ".lock"
	if fi, err := os.Lstat(lockPath); err == nil && !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s exists and is not a regular file", lockPath)
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot write credentials next to %s: %w", path, err)
	}
	if err := tryLock(lock); err != nil {
		lock.Close()
		return nil, fmt.Errorf("another enrollment for %s is in progress", path)
	}
	fail := func(err error) (*CredentialsWriter, error) {
		unlock(lock)
		return nil, err
	}
	// Lstat: a dangling symlink at the destination counts as existing.
	if _, err := os.Lstat(path); err == nil {
		if !force {
			return fail(fmt.Errorf("%s already exists (use -force to replace it)", path))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fail(fmt.Errorf("checking %s: %w", path, err))
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent.env.*")
	if err != nil {
		return fail(fmt.Errorf("cannot write credentials next to %s: %w", path, err))
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return fail(err)
	}
	return &CredentialsWriter{path: path, force: force, tmp: tmp, lock: lock}, nil
}

// Abort removes the staged file and releases the lock.
func (c *CredentialsWriter) Abort() {
	c.tmp.Close()
	os.Remove(c.tmp.Name())
	unlock(c.lock)
}

// unlock releases the lock but leaves the lock file in place: unlinking it
// would let a later enrollment lock a fresh inode while another still holds
// the old one.
func unlock(f *os.File) {
	releaseLock(f)
	f.Close()
}

// Commit writes the credentials and publishes them atomically. Without
// force it never replaces an existing file (link fails if the path exists),
// so concurrent enrollments cannot overwrite each other.
func (c *CredentialsWriter) Commit(serverURL, token string) error {
	defer unlock(c.lock)
	defer os.Remove(c.tmp.Name())
	// One KEY=VALUE per line: values with line breaks or other control
	// characters could inject extra settings into the file.
	for _, v := range []string{serverURL, token} {
		if strings.IndexFunc(v, unicode.IsControl) >= 0 {
			c.tmp.Close()
			return errors.New("refusing to write a credential containing control characters")
		}
	}
	content := "# Written by signal-agent enroll. Keep private.\n" +
		"SIGNAL_SERVER_URL=" + strings.TrimRight(serverURL, "/") + "\n" +
		"SIGNAL_AGENT_TOKEN=" + token + "\n"
	if _, err := c.tmp.WriteString(content); err != nil {
		c.tmp.Close()
		return err
	}
	if err := c.tmp.Sync(); err != nil {
		c.tmp.Close()
		return err
	}
	if err := c.tmp.Close(); err != nil {
		return err
	}
	if c.force {
		return os.Rename(c.tmp.Name(), c.path)
	}
	if err := os.Link(c.tmp.Name(), c.path); err != nil {
		return fmt.Errorf("publishing %s: %w", c.path, err)
	}
	return nil
}

// WriteCredentials stages and commits in one step (no enrollment between).
func WriteCredentials(path, serverURL, token string, force bool) error {
	w, err := StageCredentials(path, force)
	if err != nil {
		return err
	}
	return w.Commit(serverURL, token)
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
