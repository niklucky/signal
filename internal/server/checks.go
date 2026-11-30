package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/niklucky/signal/internal/check"
	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/store"
)

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

// --- dashboard --------------------------------------------------------------

type projectChecks struct {
	store.Project
	Checks []store.CheckSummary
}

type dashboardData struct {
	Projects  []projectChecks
	Ungrouped []store.CheckSummary
	HasAgents bool
}

func (s *Server) dashboardData(ctx context.Context, orgID int64) (dashboardData, error) {
	checks, err := s.store.ListCheckSummaries(ctx, orgID)
	if err != nil {
		return dashboardData{}, err
	}
	projects, err := s.store.ListProjects(ctx, orgID)
	if err != nil {
		return dashboardData{}, err
	}
	var d dashboardData
	positions := make(map[int64]int, len(projects))
	for _, p := range projects {
		positions[p.ID] = len(d.Projects)
		d.Projects = append(d.Projects, projectChecks{Project: p})
	}
	for _, c := range checks {
		if i, ok := positions[c.ProjectID]; ok {
			d.Projects[i].Checks = append(d.Projects[i].Checks, c)
		} else {
			d.Ungrouped = append(d.Ungrouped, c)
		}
	}
	return d, nil
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	orgID := sessionFrom(ctx).Org.ID
	d, err := s.dashboardData(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	agents, err := s.store.ListAgents(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.HasAgents = len(agents) > 0
	s.render(w, r, http.StatusOK, "dashboard", "Checks", "checks", d)
}

func (s *Server) handleDashboardRows(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData(r.Context(), sessionFrom(r.Context()).Org.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderPartial(w, r, "dashboard", "rows", d)
}

// --- form -------------------------------------------------------------------

type headerRow struct {
	Name, Value string
	Secret      bool
	HasStored   bool // a secret value is stored and will be kept if left empty
	// Ref identifies the saved header this row came from (its index in the
	// saved check), so a blank secret row keeps exactly that row's value.
	Ref string
}

type checkForm struct {
	ID              int64
	ProjectID       int64
	Type            string
	Name            string
	Method          string
	URL             string
	IntervalSeconds int
	TimeoutMS       int
	FollowRedirects bool
	Enabled         bool
	Body            string
	Headers         []headerRow
	Assertions      []check.Assertion
	Regions         []string
	Errors          []string
	// Browser checks.
	WaitUntil       string
	WaitForSelector string
	// Alerts.
	AlertChannels  []int64
	AlertFailures  int
	AlertLocations int
}

// alertRule returns the form's alert rule for a check.
func (f checkForm) alertRule(checkID int64) store.AlertRule {
	return store.AlertRule{CheckID: checkID, ChannelIDs: f.AlertChannels, Failures: f.AlertFailures, Locations: f.AlertLocations}
}

// withRule fills the form's alert fields from a rule.
func (f checkForm) withRule(r store.AlertRule) checkForm {
	f.AlertChannels, f.AlertFailures, f.AlertLocations = r.ChannelIDs, r.Failures, r.Locations
	return f
}

// regionOption is a checkbox on the check form.
type regionOption struct {
	Name     string
	Selected bool
	// Unavailable marks a selected region that no agent serves anymore.
	Unavailable bool
}

type formPage struct {
	Form           checkForm
	Projects       []store.Project
	RegionOptions  []regionOption
	Methods        []string
	WaitConditions []string
	SourceOpsJSON  string
	// NoBrowserAgents warns that no agent can run browser checks yet.
	NoBrowserAgents bool
	Channels        []store.Channel
	MinInterval     int
	MinTimeout      int
	MaxTimeout      int
	EmptyHeader     headerRow
	EmptyAssertion  check.Assertion
}

// sourceOpsJSON maps each assertion source to its operators, per check
// type, for the form's script.
var sourceOpsJSON = func() map[string]string {
	enc := func(sources []string, ops func(string) []string) string {
		m := map[string][]string{}
		for _, src := range sources {
			m[src] = ops(src)
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	return map[string]string{
		check.TypeHTTP:    enc(check.Sources(), check.OpsFor),
		check.TypeBrowser: enc(check.BrowserSources(), check.BrowserOpsFor),
	}
}()

// browserCapable reports whether any agent available to the org can run
// browser checks.
func browserCapable(agents []store.Agent) bool {
	return slices.ContainsFunc(agents, func(a store.Agent) bool { return a.Can(check.CapabilityBrowser) })
}

func (s *Server) renderForm(w http.ResponseWriter, r *http.Request, status int, f checkForm) {
	// Don't echo newly typed secrets when redisplaying a form after an error.
	for i := range f.Headers {
		if f.Headers[i].Secret && !f.Headers[i].HasStored && f.Headers[i].Value != "" {
			f.Headers[i].Value = ""
			f.Errors = append(f.Errors, "re-enter the value of secret header "+f.Headers[i].Name)
		}
	}
	title := "New check"
	if f.ID != 0 {
		title = "Edit " + f.Name
	}
	w.Header().Set("Cache-Control", "no-store")
	orgID := sessionFrom(r.Context()).Org.ID
	available, err := s.store.ListRegions(r.Context(), orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	channels, err := s.store.ListChannels(r.Context(), orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	page := formPage{Channels: channels,
		Form: f, RegionOptions: regionOptions(available, f.Regions),
		Methods: check.Methods(), WaitConditions: check.WaitConditions(), SourceOpsJSON: sourceOpsJSON[f.Type],
		MinInterval: check.MinIntervalSeconds, MinTimeout: check.MinTimeoutMS, MaxTimeout: check.MaxTimeoutMS,
		EmptyAssertion: check.Assertion{Source: check.SourceJSON, Op: check.OpExists},
	}
	if f.ID == 0 {
		page.Projects, err = s.store.ListProjects(r.Context(), orgID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if f.Type == check.TypeBrowser {
		page.MinInterval = check.MinBrowserIntervalSeconds
		page.EmptyAssertion = check.Assertion{Source: check.SourceSelector, Op: check.OpExists}
		agents, err := s.store.ListAgents(r.Context(), orgID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		page.NoBrowserAgents = !browserCapable(agents)
	}
	s.render(w, r, status, "check_form", title, "checks", page)
}

func regionOptions(available, selected []string) []regionOption {
	var out []regionOption
	for _, r := range available {
		out = append(out, regionOption{Name: r, Selected: slices.Contains(selected, r)})
	}
	for _, r := range selected {
		if !slices.Contains(available, r) {
			out = append(out, regionOption{Name: r, Selected: true, Unavailable: true})
		}
	}
	return out
}

func formFromCheck(c store.Check) checkForm {
	var f checkForm
	if c.Type == check.TypeBrowser && c.Browser != nil {
		f = checkForm{
			ID: c.ID, Type: c.Type, Name: c.Name, URL: c.Browser.URL,
			IntervalSeconds: c.IntervalSeconds, TimeoutMS: c.TimeoutMS, Enabled: c.Enabled,
			Assertions: c.Browser.Assertions, Regions: c.Regions,
			WaitUntil: c.Browser.WaitUntil, WaitForSelector: c.Browser.WaitForSelector,
		}
	} else {
		f = checkForm{
			ID: c.ID, Type: check.TypeHTTP, Name: c.Name, Method: c.Config.Method, URL: c.Config.URL,
			IntervalSeconds: c.IntervalSeconds, TimeoutMS: c.TimeoutMS,
			FollowRedirects: c.Config.FollowRedirects, Enabled: c.Enabled, Body: c.Config.Body,
			Assertions: c.Config.Assertions, Regions: c.Regions,
		}
	}
	for i, h := range c.Headers() {
		row := headerRow{Name: h.Name, Secret: h.Secret, Ref: strconv.Itoa(i)}
		if h.Secret {
			row.HasStored = true // never send secret values back to the browser
		} else {
			row.Value = h.Value
		}
		f.Headers = append(f.Headers, row)
	}
	return f
}

// parseCheckForm reads the posted form. existing is the stored check when
// editing, used to keep secret header values the user left blank.
func (s *Server) parseCheckForm(r *http.Request, existing *store.Check) (checkForm, store.Check, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, 512<<10)
	if err := r.ParseForm(); err != nil {
		return checkForm{}, store.Check{}, err
	}
	pf := r.PostForm
	f := checkForm{
		Type:            check.TypeHTTP,
		Name:            strings.TrimSpace(pf.Get("name")),
		Method:          strings.ToUpper(strings.TrimSpace(pf.Get("method"))),
		URL:             strings.TrimSpace(pf.Get("url")),
		FollowRedirects: pf.Get("follow_redirects") == "1",
		Enabled:         pf.Get("enabled") == "1",
		Body:            pf.Get("body"),
	}
	var problems []string
	var err error
	if raw := pf.Get("project_id"); existing == nil && raw != "" {
		if f.ProjectID, err = strconv.ParseInt(raw, 10, 64); err != nil || f.ProjectID < 0 {
			problems = append(problems, "choose a valid project")
		}
	}
	if f.IntervalSeconds, err = strconv.Atoi(pf.Get("interval_seconds")); err != nil {
		problems = append(problems, "interval must be a number")
	}
	if f.TimeoutMS, err = strconv.Atoi(pf.Get("timeout_ms")); err != nil {
		problems = append(problems, "timeout must be a number")
	}
	if f.Name == "" {
		problems = append(problems, "name is required")
	} else if len(f.Name) > 200 {
		problems = append(problems, "name is too long")
	}

	// The type is chosen on creation and never changes.
	if existing != nil {
		f.ID, f.Type = existing.ID, existing.Type
	} else if pf.Get("type") == check.TypeBrowser {
		f.Type = check.TypeBrowser
	}
	if f.Type == check.TypeBrowser {
		f.Method, f.Body, f.FollowRedirects = "", "", false
		f.WaitUntil = pf.Get("wait_until")
		if f.WaitUntil == check.WaitLoad {
			f.WaitUntil = "" // the default
		}
		f.WaitForSelector = strings.TrimSpace(pf.Get("wait_for_selector"))
	}
	// keep resolves a blank secret row to the saved value it refers to: the
	// ref must name a secret header of this check with the same name, and
	// each saved header can be kept by at most one row.
	usedRefs := map[int]bool{}
	keep := func(ref, name string) (string, bool) {
		idx, err := strconv.Atoi(ref)
		if err != nil || existing == nil || idx < 0 || idx >= len(existing.Headers()) || usedRefs[idx] {
			return "", false
		}
		saved := existing.Headers()[idx]
		if !saved.Secret || !strings.EqualFold(saved.Name, name) {
			return "", false
		}
		usedRefs[idx] = true
		return saved.Value, true
	}

	names, values, secrets, refs := pf["header_name"], pf["header_value"], pf["header_secret"], pf["header_ref"]
	var headers []check.Header
	for i, name := range names {
		name = strings.TrimSpace(name)
		value := at(values, i)
		isSecret := at(secrets, i) == "1"
		if name == "" {
			continue
		}
		row := headerRow{Name: name, Value: value, Secret: isSecret, Ref: at(refs, i)}
		h := check.Header{Name: name, Value: value, Secret: isSecret}
		// Validate the plaintext: after encryption the value is always a
		// valid header value, even when the secret itself is not.
		if !httpguts.ValidHeaderFieldValue(value) {
			problems = append(problems, "invalid value for header "+name)
		}
		// Secret values are measured here, as plaintext; ValidateForSave
		// only sees their ciphertext. Kept (blank) secrets are not re-checked.
		if isSecret && len(value) > check.MaxHeaderValue {
			problems = append(problems, fmt.Sprintf("value of header %s exceeds %d bytes", name, check.MaxHeaderValue))
		}
		if isSecret {
			if value == "" {
				enc, ok := keep(row.Ref, name)
				if ok {
					h.Value = enc
				} else {
					problems = append(problems, "secret header "+name+" needs a value")
				}
				row.HasStored = ok
			} else if enc, err := s.box.Encrypt(value); err != nil {
				return f, store.Check{}, err
			} else {
				h.Value = enc
			}
		}
		f.Headers = append(f.Headers, row)
		headers = append(headers, h)
	}

	for _, raw := range pf["regions"] {
		reg, err := store.NormalizeRegion(raw)
		if err != nil || reg == "" {
			problems = append(problems, "invalid region "+strconv.Quote(raw))
			continue
		}
		if !slices.Contains(f.Regions, reg) {
			f.Regions = append(f.Regions, reg)
		}
	}
	if len(f.Regions) > store.MaxRegionsPerCheck {
		problems = append(problems, fmt.Sprintf("at most %d regions per check", store.MaxRegionsPerCheck))
	}
	slices.Sort(f.Regions)

	sources, paths, ops, avals := pf["assert_source"], pf["assert_path"], pf["assert_op"], pf["assert_value"]
	for i, src := range sources {
		if src == "" {
			continue
		}
		a := check.Assertion{
			Source: src,
			Path:   strings.TrimSpace(at(paths, i)),
			Op:     at(ops, i),
			Value:  at(avals, i),
		}
		if a.Source != check.SourceJSONSchema && a.Source != check.SourceBody {
			a.Value = strings.TrimSpace(a.Value)
		}
		if !usesPath(f.Type, a.Source) {
			a.Path = ""
		}
		if a.Op == check.OpExists || a.Op == check.OpNotExists || a.Op == check.OpNotBlank {
			a.Value = ""
		}
		f.Assertions = append(f.Assertions, a)
	}

	def := store.DefaultAlertRule(0)
	f.AlertFailures, f.AlertLocations = def.Failures, def.Locations
	if v := pf.Get("alert_failures"); v != "" {
		if f.AlertFailures, err = strconv.Atoi(v); err != nil || f.AlertFailures < 1 || f.AlertFailures > 10 {
			problems = append(problems, "alert after 1 to 10 failed runs in a row")
		}
	}
	if v := pf.Get("alert_locations"); v != "" {
		if f.AlertLocations, err = strconv.Atoi(v); err != nil || f.AlertLocations < 1 || f.AlertLocations > 50 {
			problems = append(problems, "alert when 1 to 50 locations fail")
		}
	}
	for _, raw := range pf["alert_channel"] {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 && !slices.Contains(f.AlertChannels, id) {
			f.AlertChannels = append(f.AlertChannels, id)
		}
	}
	if len(f.AlertChannels) > store.MaxChannels {
		problems = append(problems, "too many alert channels")
	}

	c := store.Check{
		ID: f.ID, Name: f.Name, Type: f.Type, Enabled: f.Enabled, Regions: f.Regions,
		IntervalSeconds: f.IntervalSeconds, TimeoutMS: f.TimeoutMS,
	}
	if f.Type == check.TypeBrowser {
		c.Browser = &check.BrowserConfig{
			Headers: headers, URL: f.URL, WaitUntil: f.WaitUntil, WaitForSelector: f.WaitForSelector, Assertions: f.Assertions,
		}
	} else {
		c.Config = check.HTTPConfig{
			Method: f.Method, URL: f.URL, Headers: headers, Body: f.Body,
			FollowRedirects: f.FollowRedirects, Assertions: f.Assertions,
		}
	}
	spec := c.Spec()
	var previous *check.Spec
	if existing != nil {
		p := existing.Spec()
		previous = &p
	}
	if err := spec.ValidateForSave(previous); err != nil {
		var ve *check.ValidationError
		if !errors.As(err, &ve) {
			return f, c, err
		}
		problems = append(problems, ve.Problems...)
	}
	f.Errors = problems
	return f, c, nil
}

// usesPath reports whether an assertion source takes a path: a header name,
// JSON path, CSS selector, or a filter for counted page messages.
func usesPath(typ, source string) bool {
	if typ == check.TypeBrowser {
		switch source {
		case check.SourceSelector, check.SourceJSErrors, check.SourceConsoleErrors, check.SourceFailedRequests:
			return true
		}
		return false
	}
	return source == check.SourceHeader || source == check.SourceJSON
}

func at(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return ""
}

// --- create / edit ----------------------------------------------------------

func (s *Server) handleNewCheck(w http.ResponseWriter, r *http.Request) {
	// New checks alert every channel of the org by default.
	channels, err := s.store.ListChannels(r.Context(), sessionFrom(r.Context()).Org.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rule := store.DefaultAlertRule(0)
	for _, ch := range channels {
		rule.ChannelIDs = append(rule.ChannelIDs, ch.ID)
	}
	if r.URL.Query().Get("type") == check.TypeBrowser {
		s.renderForm(w, r, http.StatusOK, checkForm{
			Type: check.TypeBrowser, IntervalSeconds: 300, TimeoutMS: 30_000, Enabled: true,
			Assertions: []check.Assertion{
				{Source: check.SourcePage, Op: check.OpNotBlank},
				{Source: check.SourceJSErrors, Op: check.OpEq, Value: "0"},
			},
		}.withRule(rule))
		return
	}
	s.renderForm(w, r, http.StatusOK, checkForm{
		Type: check.TypeHTTP, Method: http.MethodGet, IntervalSeconds: 60, TimeoutMS: 10_000, FollowRedirects: true, Enabled: true,
		Assertions: []check.Assertion{{Source: check.SourceStatusCode, Op: check.OpIn, Value: "200-299"}},
	}.withRule(rule))
}

func (s *Server) handleCreateCheck(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	f, c, err := s.parseCheckForm(r, nil)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(f.Errors) > 0 {
		s.renderForm(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	c.OrgID = sess.Org.ID
	created, err := s.store.CreateCheckWithRuleInProject(r.Context(), c, f.alertRule(0), f.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		f.Errors = append(f.Errors, "This project is unavailable. Choose another project or leave the check ungrouped.")
		s.renderForm(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.setFlash(w, "Check created. Agents will pick it up within about 30 seconds.")
	http.Redirect(w, r, "/checks/"+strconv.FormatInt(created.ID, 10), http.StatusSeeOther)
}

func (s *Server) handleEditCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	orgID := sessionFrom(r.Context()).Org.ID
	c, err := s.store.GetCheck(r.Context(), orgID, id)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	rule, err := s.store.GetAlertRule(r.Context(), orgID, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderForm(w, r, http.StatusOK, formFromCheck(c).withRule(rule))
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	sess := sessionFrom(r.Context())
	existing, err := s.store.GetCheck(r.Context(), sess.Org.ID, id)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	f, c, err := s.parseCheckForm(r, &existing)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(f.Errors) > 0 {
		s.renderForm(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	c.OrgID = sess.Org.ID
	if err := s.store.UpdateCheckWithRule(r.Context(), c, f.alertRule(c.ID)); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Check saved.")
	http.Redirect(w, r, "/checks/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (s *Server) handleToggleCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	orgID := sessionFrom(r.Context()).Org.ID
	c, err := s.store.GetCheck(r.Context(), orgID, id)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	if err := s.store.SetCheckEnabled(r.Context(), orgID, id, !c.Enabled); err != nil {
		s.storeErr(w, r, err)
		return
	}
	http.Redirect(w, r, "/checks/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func (s *Server) handleDeleteCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	if err := s.store.DeleteCheck(r.Context(), sessionFrom(r.Context()).Org.ID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	s.setFlash(w, "Check deleted.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// --- detail -----------------------------------------------------------------

var ranges = map[string]time.Duration{"1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour}
var rangeOrder = []string{"1h", "24h", "7d", "30d", "90d"}

// useRollups reports whether a range is served from hourly rollups rather
// than raw results (percentiles then come from mergeable histograms).
func useRollups(d time.Duration) bool { return d > 24*time.Hour }

// rollupsReady reports whether a long range can be served from rollups: only
// once the backfill covers retained raw history. Until then raw results are
// used so counts and uptime are complete.
func (s *Server) rollupsReady(ctx context.Context, d time.Duration) (bool, error) {
	if !useRollups(d) {
		return false, nil
	}
	return s.store.BackfillComplete(ctx)
}

func parseRange(r *http.Request) (string, time.Duration) {
	key := r.URL.Query().Get("range")
	if d, ok := ranges[key]; ok {
		return key, d
	}
	return "24h", ranges["24h"]
}

type detailData struct {
	Check         store.Check
	Projects      []store.Project
	ProjectID     int64
	Status        string
	Range         string
	Ranges        []string
	Group         string
	Rollups       bool
	Regions       []regionRow
	Stats         []store.AgentStats
	Results       []store.StoredResult
	TLSExpiresAt  *time.Time
	Incidents     []store.Incident
	AlertFailures int
	// Browser checks: the newest result with page details, and whether
	// any agent can run browser checks at all.
	LatestBrowser   *store.StoredResult
	NoBrowserAgents bool
}

func (s *Server) handleCheckDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	ctx := r.Context()
	orgID := sessionFrom(ctx).Org.ID
	c, err := s.store.GetCheck(ctx, orgID, id)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	rangeKey, dur := parseRange(r)
	since := time.Now().Add(-dur)
	rollups, err := s.rollupsReady(ctx, dur)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var stats []store.AgentStats
	if rollups {
		stats, err = s.store.CheckStatsHourly(ctx, orgID, id, since)
	} else {
		stats, err = s.store.CheckStats(ctx, orgID, id, since)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	regionStats, err := s.store.CheckRegionStats(ctx, orgID, id, since, rollups)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	results, err := s.store.RecentResults(ctx, orgID, id, 50)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := detailData{Check: c, Range: rangeKey, Ranges: rangeOrder, Group: parseGroup(r), Rollups: rollups,
		Regions: regionRows(regionStats), Stats: stats, Results: results}
	if d.ProjectID, err = s.store.CheckProjectID(ctx, orgID, id); err != nil {
		s.storeErr(w, r, err)
		return
	}
	if d.Projects, err = s.store.ListProjects(ctx, orgID); err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, res := range results {
		if res.TLSExpiresAt != nil {
			d.TLSExpiresAt = res.TLSExpiresAt
			break
		}
	}
	if c.Type == check.TypeBrowser {
		for i := range results {
			if results[i].Browser != nil && results[i].Browser.FinalURL != "" {
				d.LatestBrowser = &results[i]
				break
			}
		}
		agents, err := s.store.ListAgents(ctx, orgID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.NoBrowserAgents = !browserCapable(agents)
	}
	if d.Incidents, err = s.store.ListIncidents(ctx, orgID, id, 10); err != nil {
		s.serverError(w, r, err)
		return
	}
	rule, err := s.store.GetAlertRule(ctx, orgID, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.AlertFailures = rule.Failures
	d.Status = detailStatus(c, results)
	s.render(w, r, http.StatusOK, "check_detail", c.Name, "checks", d)
}

// detailStatus derives status from each agent's latest recent result.
func detailStatus(c store.Check, results []store.StoredResult) string {
	if !c.Enabled {
		return "paused"
	}
	cutoff := time.Now().Add(-3 * time.Duration(c.IntervalSeconds) * time.Second)
	seen := map[int64]bool{}
	up, total := 0, 0
	for _, r := range results { // newest first
		if seen[r.AgentID] || r.StartedAt.Before(cutoff) {
			continue
		}
		seen[r.AgentID] = true
		total++
		if r.OK {
			up++
		}
	}
	switch {
	case total == 0:
		return "pending"
	case up == total:
		return "up"
	case up == 0:
		return "down"
	}
	return "degraded"
}

type seriesJSON struct {
	X           []int64      `json:"x"`
	Series      []seriesLine `json:"series"`
	Failures    []*int       `json:"failures"`
	MaxFailures int          `json:"max_failures"`
}

type seriesLine struct {
	Label string     `json:"label"`
	Data  []*float64 `json:"data"`
}

// handleCheckSeries returns response times bucketed per agent, aligned on a
// common time axis for uPlot. Bucket size keeps the chart near 600 points.
func (s *Server) handleCheckSeries(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	ctx := r.Context()
	orgID := sessionFrom(ctx).Org.ID
	c, err := s.store.GetCheck(ctx, orgID, id)
	if err != nil {
		s.storeErr(w, r, err)
		return
	}
	_, dur := parseRange(r)
	since := time.Now().Add(-dur)
	rollups, err := s.rollupsReady(ctx, dur)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var points []store.SeriesBucket
	if rollups {
		// Whole hours, ~600 points at most.
		bucket := max(3600, int64(dur.Seconds())/600/3600*3600)
		points, err = s.store.SeriesHourly(ctx, orgID, id, since, bucket)
	} else {
		bucket := max(int64(c.IntervalSeconds), int64(dur.Seconds())/600)
		points, err = s.store.Series(ctx, orgID, id, since, bucket)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	agents, err := s.store.ListAgents(ctx, orgID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(alignSeries(points, agents, parseGroup(r)))
}

func parseGroup(r *http.Request) string {
	if r.URL.Query().Get("group") == "agent" {
		return "agent"
	}
	return "region"
}

// alignSeries puts buckets on a common time axis for uPlot, one line per
// region (default) or per agent. Lines are keyed by region value or agent
// ID (never by display label, so equally named agents stay separate);
// lines merging several agents are weighted by successful runs.
func alignSeries(points []store.SeriesBucket, agents []store.Agent, group string) seriesJSON {
	byID := map[int64]store.Agent{}
	nameCount := map[string]int{}
	for _, a := range agents {
		byID[a.ID] = a
		nameCount[a.Name+"\x00"+a.Region]++
	}
	keyOf := func(agentID int64) string {
		if group == "agent" {
			return "a" + strconv.FormatInt(agentID, 10)
		}
		return "r" + byID[agentID].Region
	}
	labelOf := func(agentID int64) string {
		a, ok := byID[agentID]
		switch {
		case !ok:
			return "agent " + strconv.FormatInt(agentID, 10)
		case group != "agent" && a.Region == "":
			return "no region"
		case group != "agent":
			return a.Region
		}
		l := a.Name
		if a.Region != "" {
			l += " (" + a.Region + ")"
		}
		if nameCount[a.Name+"\x00"+a.Region] > 1 {
			l += " #" + strconv.FormatInt(a.ID, 10)
		}
		return l
	}
	type acc struct {
		sum float64
		n   int
	}
	lines := map[string]map[int64]*acc{} // key -> bucket -> weighted sum
	labels := map[string]string{}
	fails := map[int64]int{}
	buckets := map[int64]bool{}
	for _, p := range points {
		buckets[p.Bucket] = true
		fails[p.Bucket] += p.Failures
		if p.AvgMS == nil || p.OKRuns == 0 {
			continue
		}
		k := keyOf(p.AgentID)
		labels[k] = labelOf(p.AgentID)
		if lines[k] == nil {
			lines[k] = map[int64]*acc{}
		}
		a := lines[k][p.Bucket]
		if a == nil {
			a = &acc{}
			lines[k][p.Bucket] = a
		}
		a.sum += *p.AvgMS * float64(p.OKRuns)
		a.n += p.OKRuns
	}
	out := seriesJSON{X: make([]int64, 0, len(buckets)), Series: []seriesLine{}}
	for b := range buckets {
		out.X = append(out.X, b)
	}
	slices.Sort(out.X)
	keys := make([]string, 0, len(lines))
	for k := range lines {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if labels[keys[i]] != labels[keys[j]] {
			return labels[keys[i]] < labels[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		line := seriesLine{Label: labels[k], Data: make([]*float64, len(out.X))}
		for i, b := range out.X {
			if a := lines[k][b]; a != nil && a.n > 0 {
				v := a.sum / float64(a.n)
				line.Data[i] = &v
			}
		}
		out.Series = append(out.Series, line)
	}
	out.Failures = make([]*int, len(out.X))
	for i, b := range out.X {
		if n := fails[b]; n > 0 {
			out.Failures[i] = &n
			out.MaxFailures = max(out.MaxFailures, n)
		}
	}
	return out
}

// regionRow is a region with its latency broken into request phases, as
// percentages of the widest region's mean total (for the phase bars).
type regionRow struct {
	store.RegionStats
	Name                                           string
	DNSPct, ConnectPct, TLSPct, ServerPct, XferPct float64
	ServerMS, XferMS                               float64
}

// regionRows derives phase segments. TTFB includes DNS, connect and TLS, so
// server time is TTFB minus those; transfer is total minus TTFB.
func regionRows(stats []store.RegionStats) []regionRow {
	out := make([]regionRow, 0, len(stats))
	widest := 0.0
	for _, s := range stats {
		row := regionRow{RegionStats: s, Name: s.Region}
		if row.Name == "" {
			row.Name = "no region"
		}
		row.ServerMS = max(0, s.TTFBms-s.DNSms-s.Connectms-s.TLSms)
		row.XferMS = max(0, s.AvgMS-s.TTFBms)
		// Scale against the larger of the mean total and the phase sum, so
		// a bar never overflows even if phase means do not add up exactly.
		widest = max(widest, s.AvgMS, s.DNSms+s.Connectms+s.TLSms+row.ServerMS+row.XferMS)
		out = append(out, row)
	}
	for i := range out {
		row := &out[i]
		if widest > 0 {
			pct := func(v float64) float64 { return v / widest * 100 }
			row.DNSPct, row.ConnectPct, row.TLSPct = pct(row.DNSms), pct(row.Connectms), pct(row.TLSms)
			row.ServerPct, row.XferPct = pct(row.ServerMS), pct(row.XferMS)
		}
	}
	return out
}

// decryptHeaders returns a copy of headers with secret values decrypted.
func (s *Server) decryptHeaders(headers []check.Header) ([]check.Header, error) {
	if headers == nil {
		return nil, nil
	}
	out := make([]check.Header, len(headers))
	for i, h := range headers {
		if h.Secret && secret.IsEncrypted(h.Value) {
			v, err := s.box.Decrypt(h.Value)
			if err != nil {
				return nil, err
			}
			h.Value = v
		}
		out[i] = h
	}
	return out, nil
}
