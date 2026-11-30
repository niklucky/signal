package server_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/store"
)

func TestCheckProjects(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, org := e.user(t, "alice@example.com")
	bob, bobOrg := e.user(t, "bob@example.com")
	base := e.srv.URL
	if resp, body := postForm(t, alice, base+"/projects", url.Values{"name": {"  Storefront  "}}); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Storefront") {
		t.Fatalf("creating project: status %d, body %s", resp.StatusCode, body)
	}
	projects, err := e.st.ListProjects(ctx, org.ID)
	if err != nil || len(projects) != 1 || projects[0].Name != "Storefront" {
		t.Fatalf("unexpected projects: %v, %v", projects, err)
	}
	project := projects[0]
	projectPath := fmt.Sprintf("/projects/%d", project.ID)
	if resp, _ := postForm(t, alice, base+"/projects", url.Values{"name": {"storefront"}}); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate project name: status %d", resp.StatusCode)
	}
	foreignProject, err := e.st.SaveProject(ctx, bobOrg.ID, store.Project{Name: "Storefront"})
	if err != nil {
		t.Fatal(err)
	}
	validForm := func(typ, name string) url.Values {
		return url.Values{
			"type": {typ}, "name": {name}, "method": {"GET"}, "url": {"https://example.com"},
			"enabled": {"1"}, "interval_seconds": {"300"}, "timeout_ms": {"5000"},
			"project_id": {strconv.FormatInt(project.ID, 10)},
		}
	}
	foreign := validForm(check.TypeHTTP, "Foreign project check")
	foreign.Set("project_id", strconv.FormatInt(foreignProject, 10))
	foreign.Set("header_name", "X-Test-Secret")
	foreign.Set("header_secret", "1")
	foreign.Set("header_value", "must-stay-secret")
	if resp, body := postForm(t, alice, base+"/checks", foreign); resp.StatusCode != http.StatusUnprocessableEntity ||
		!strings.Contains(body, "This project is unavailable") || strings.Contains(body, "must-stay-secret") {
		t.Fatalf("creating check in a foreign project: status %d", resp.StatusCode)
	}
	if checks, err := e.st.ListCheckSummaries(ctx, org.ID); err != nil || len(checks) != 0 {
		t.Fatalf("failed creation left %d checks: %v", len(checks), err)
	}
	invalid := validForm(check.TypeHTTP, "Health API")
	invalid.Set("url", "ftp://example.com")
	if resp, body := postForm(t, alice, base+"/checks", invalid); resp.StatusCode != http.StatusUnprocessableEntity ||
		!strings.Contains(body, fmt.Sprintf(`value="%d" selected>Storefront`, project.ID)) {
		t.Fatalf("validation error lost selected project: status %d", resp.StatusCode)
	}
	createCheck := func(typ, name string) store.Check {
		t.Helper()
		code, page := get(t, alice, base+"/checks/new?type="+typ)
		if code != http.StatusOK || !strings.Contains(page, `name="project_id"`) ||
			!strings.Contains(page, fmt.Sprintf(`value="%d">Storefront`, project.ID)) ||
			strings.Contains(page, fmt.Sprintf(`value="%d">Storefront`, foreignProject)) {
			t.Fatalf("new %s check form has incorrect project options: status %d", typ, code)
		}
		resp, body := postForm(t, alice, base+"/checks", validForm(typ, name))
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, fmt.Sprintf(`value="%d" selected>Storefront`, project.ID)) {
			t.Fatalf("creating %s check in project: status %d", typ, resp.StatusCode)
		}
		c, err := e.st.GetCheck(ctx, org.ID, lastID(t, resp))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	api := createCheck(check.TypeHTTP, "Health API")
	browser := createCheck(check.TypeBrowser, "Shop homepage")
	agent, err := e.st.CreateAgent(ctx, &org.ID, "local", "local", []byte("some-hash"))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := e.st.InsertResults(ctx, agent, []check.Result{{CheckID: browser.ID, CheckRevision: browser.Revision, StartedAt: time.Now(), OK: true}}); err != nil || n != 1 {
		t.Fatalf("recording check history: inserted %d, %v", n, err)
	}
	move := func(client *http.Client, checkID, projectID int64, want int) {
		t.Helper()
		resp, _ := postForm(t, client, fmt.Sprintf("%s/checks/%d/project", base, checkID), url.Values{"project_id": {strconv.FormatInt(projectID, 10)}})
		if resp.StatusCode != want {
			t.Fatalf("moving check %d to project %d: status %d, want %d", checkID, projectID, resp.StatusCode, want)
		}
	}
	move(alice, api.ID, foreignProject, http.StatusNotFound)
	move(bob, api.ID, foreignProject, http.StatusNotFound)
	move(alice, api.ID, project.ID, http.StatusOK)
	move(alice, browser.ID, project.ID, http.StatusOK)
	_, detail := get(t, alice, fmt.Sprintf("%s/checks/%d", base, browser.ID))
	if !strings.Contains(detail, fmt.Sprintf(`value="%d" selected>Storefront`, project.ID)) {
		t.Fatal("check detail does not show the selected project")
	}
	for _, path := range []string{"/", "/checks/rows"} {
		code, body := get(t, alice, base+path)
		_, group, found := strings.Cut(body, fmt.Sprintf(`<tbody id="project-%d">`, project.ID))
		group, _, _ = strings.Cut(group, "</tbody>")
		if code != http.StatusOK || !found || !strings.Contains(group, "Health API") || !strings.Contains(group, "Shop homepage") {
			t.Fatalf("%s does not group both checks: status %d, group %q", path, code, group)
		}
	}
	if code, _ := get(t, bob, base+projectPath+"/edit"); code != http.StatusNotFound {
		t.Fatalf("foreign project edit page: status %d", code)
	}
	if resp, _ := postForm(t, bob, base+projectPath+"/delete", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign project removal: status %d", resp.StatusCode)
	}
	if resp, body := postForm(t, alice, base+projectPath, url.Values{"name": {"Retail"}}); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Retail") {
		t.Fatalf("renaming project: status %d", resp.StatusCode)
	}
	otherProject, err := e.st.SaveProject(ctx, org.ID, store.Project{Name: "Backend"})
	if err != nil {
		t.Fatal(err)
	}
	move(alice, api.ID, otherProject, http.StatusOK)
	if id, err := e.st.CheckProjectID(ctx, org.ID, api.ID); err != nil || id != otherProject {
		t.Fatalf("check was not moved to the new project: project %d, %v", id, err)
	}
	move(alice, api.ID, 0, http.StatusOK)
	_, body := get(t, alice, base+"/")
	_, ungrouped, found := strings.Cut(body, "Ungrouped</th>")
	if !found || !strings.Contains(ungrouped, "Health API") || strings.Contains(ungrouped, "Shop homepage") {
		t.Fatal("clearing a project's membership did not move the check to Ungrouped")
	}
	if resp, _ := postForm(t, alice, base+projectPath+"/delete", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("removing project: status %d", resp.StatusCode)
	}
	if id, err := e.st.CheckProjectID(ctx, org.ID, browser.ID); err != nil || id != 0 {
		t.Fatalf("check lost or still assigned after project removal: project %d, %v", id, err)
	}
	if c, err := e.st.GetCheck(ctx, org.ID, browser.ID); err != nil || c.Revision != browser.Revision {
		t.Fatalf("grouping changed the check revision: %d, %v", c.Revision, err)
	}
	if rows, err := e.st.RecentResults(ctx, org.ID, browser.ID, 10); err != nil || len(rows) != 1 {
		t.Fatalf("grouping changed the check's run history: %d results, %v", len(rows), err)
	}
}
