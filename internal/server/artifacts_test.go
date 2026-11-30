package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
)

func TestBrowserHeadersAndArtifacts(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, org := e.user(t, "alice@example.com")
	bob, _ := e.user(t, "bob@example.com")

	// Browser checks take headers; secret ones are encrypted and kept.
	form := url.Values{
		"type": {"browser"}, "name": {"Shop"}, "url": {"https://shop.example.com/"},
		"interval_seconds": {"60"}, "timeout_ms": {"20000"}, "enabled": {"1"},
		"header_name": {"Cookie", "Accept-Language"}, "header_value": {"session=TOPSECRET", "de"}, "header_secret": {"1", "0"},
	}
	resp, _ := alice.PostForm(e.srv.URL+"/checks", form)
	resp.Body.Close()
	parts := strings.Split(resp.Request.URL.Path, "/")
	id, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil {
		t.Fatalf("create: %s", resp.Request.URL)
	}
	c, _ := e.st.GetCheck(ctx, org.ID, id)
	if len(c.Browser.Headers) != 2 || !secret.IsEncrypted(c.Browser.Headers[0].Value) || c.Browser.Headers[1].Value != "de" {
		t.Fatalf("stored headers: %+v", c.Browser.Headers)
	}
	if _, page := get(t, alice, e.srv.URL+"/checks/"+itoa(id)+"/edit"); strings.Contains(page, "TOPSECRET") || !strings.Contains(page, "own origin") {
		t.Fatal("edit form leaks the secret or lacks the origin note")
	}
	form.Set("name", "Shop 2")
	form["header_value"] = []string{"", "de"}
	form["header_ref"] = []string{"0", "1"}
	resp, _ = alice.PostForm(e.srv.URL+"/checks/"+itoa(id), form)
	resp.Body.Close()
	c2, _ := e.st.GetCheck(ctx, org.ID, id)
	if c2.Name != "Shop 2" || c2.Browser.Headers[0].Value != c.Browser.Headers[0].Value {
		t.Fatalf("secret not kept on edit: %+v", c2.Browser.Headers)
	}

	// Agents get the decrypted value.
	tok := secret.NewToken(server.AgentTokenPrefix)
	if _, err := e.st.CreateAgent(ctx, &org.ID, "fra", "", secret.HashToken(tok)); err != nil {
		t.Fatal(err)
	}
	cr := getChecksWith(t, e, tok, "?limit=10", map[string]string{"X-Signal-Agent-Capabilities": "browser"})
	if len(cr.Checks) != 1 || cr.Checks[0].Browser.Headers[0].Value != "session=TOPSECRET" {
		t.Fatalf("agent spec headers: %+v", cr.Checks)
	}

	// A failed run's screenshot and request log are stored apart from the
	// result; a non-JPEG "screenshot" is dropped.
	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{1}, 1000)...)
	post := func(runID string, shot []byte, startedAt time.Time, ok bool) {
		res := check.Result{RunID: runID, CheckID: id, StartedAt: startedAt, OK: ok, Error: "assertion failed: x", StatusCode: 200,
			Browser: &check.BrowserResult{FinalURL: "https://shop.example.com/", Screenshot: shot,
				RequestLog: []check.RequestEntry{{URL: "https://shop.example.com/", Method: "GET", Type: "Document", Status: 200, DurationMS: 120},
					{URL: "https://cdn.example.com/<x>.js", Type: "Script", Status: 404, StartMS: 130, DurationMS: 40}}}}
		body, _ := json.Marshal(server.ResultsRequest{Results: []check.Result{res}})
		r := agentReq(t, "POST", e.srv.URL+"/api/agent/v1/results", tok, bytes.NewReader(body), nil)
		r.Body.Close()
	}
	now := time.Now().UTC()
	post("r1", jpeg, now, false)
	// Uploaded later but ran earlier (an agent draining its backlog).
	post("r2", []byte("<svg onload=alert(1)>"), now.Add(-time.Hour), false)
	// Passing runs keep no artifacts.
	post("r3", jpeg, now.Add(-2*time.Hour), true)
	results, _ := e.st.RecentResults(ctx, org.ID, id, 10)
	if len(results) != 3 || results[2].HasArtifacts {
		t.Fatalf("passing run kept artifacts: %+v", results)
	}
	results = results[:2]
	if !results[0].HasArtifacts || results[0].Browser.Screenshot != nil || results[0].Browser.RequestLog != nil {
		t.Fatalf("results: %+v", results)
	}
	r1, r2 := results[0], results[1] // by started_at: r1 ran later, r2 was uploaded later
	if r1.ID > r2.ID {
		t.Fatal("expected r2 to be stored after r1")
	}
	a1, err := e.st.GetArtifacts(ctx, org.ID, id, r1.ID)
	if err != nil || !bytes.Equal(a1.Screenshot, jpeg) || len(a1.RequestLog) != 2 {
		t.Fatalf("artifacts r1: %v %d %d", err, len(a1.Screenshot), len(a1.RequestLog))
	}
	if a2, _ := e.st.GetArtifacts(ctx, org.ID, id, r2.ID); a2.Screenshot != nil || len(a2.RequestLog) != 2 {
		t.Fatalf("non-JPEG screenshot kept: %d bytes", len(a2.Screenshot))
	}

	// Pages: link from the check, the result page and the image.
	if _, page := get(t, alice, e.srv.URL+"/checks/"+itoa(id)); !strings.Contains(page, "/results/"+itoa(r1.ID)) {
		t.Error("detail page lacks the artifacts link")
	}
	code, page := get(t, alice, e.srv.URL+"/checks/"+itoa(id)+"/results/"+itoa(r1.ID))
	if code != http.StatusOK || !strings.Contains(page, "screenshot.jpg") || !strings.Contains(page, "cdn.example.com/&lt;x&gt;.js") {
		t.Fatalf("result page: %d", code)
	}
	img, err := alice.Get(e.srv.URL + "/checks/" + itoa(id) + "/results/" + itoa(r1.ID) + "/screenshot.jpg")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(img.Body)
	img.Body.Close()
	if img.StatusCode != 200 || img.Header.Get("Content-Type") != "image/jpeg" || !bytes.Equal(b, jpeg) || img.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("screenshot: %d %s", img.StatusCode, img.Header.Get("Content-Type"))
	}
	if code, _ := get(t, alice, e.srv.URL+"/checks/"+itoa(id)+"/results/"+itoa(r2.ID)+"/screenshot.jpg"); code != http.StatusNotFound {
		t.Errorf("missing screenshot: %d", code)
	}
	// Other orgs get 404s.
	for _, u := range []string{"/checks/" + itoa(id) + "/results/" + itoa(r1.ID), "/checks/" + itoa(id) + "/results/" + itoa(r1.ID) + "/screenshot.jpg"} {
		if code, _ := get(t, bob, e.srv.URL+u); code != http.StatusNotFound {
			t.Errorf("bob %s: %d", u, code)
		}
	}

	// Pruning keeps the artifacts of the runs that ran last, whatever the
	// upload order.
	if n, err := e.st.PruneArtifacts(ctx, 1); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if _, err := e.st.GetArtifacts(ctx, org.ID, id, r2.ID); err != store.ErrNotFound {
		t.Fatalf("artifacts of the earlier run kept: %v", err)
	}
	if _, err := e.st.GetArtifacts(ctx, org.ID, id, r1.ID); err != nil {
		t.Fatalf("artifacts of the latest run pruned: %v", err)
	}

	// Headers the browser refuses are rejected when saving.
	form.Set("header_name", "Keep-Alive")
	form["header_name"] = []string{"Keep-Alive"}
	form["header_value"] = []string{"timeout=5"}
	form["header_secret"] = []string{"0"}
	form["header_ref"] = nil
	resp, _ = alice.PostForm(e.srv.URL+"/checks/"+itoa(id), form)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("Keep-Alive header accepted: %d", resp.StatusCode)
	}
}
