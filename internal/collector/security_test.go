package collector

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/jedwards1230/gh-workflow-exporter/internal/config"
	"github.com/jedwards1230/gh-workflow-exporter/internal/github"
)

// GitHub's refusals, as returned by the live API (denied is GitHub's
// documented answer to an App without the permission).
var (
	dependabotOff   = refusal{status: 403, message: "Dependabot alerts are disabled for this repository."}
	secretsOff      = refusal{status: 404, message: "Secret scanning is disabled on this repository."}
	codeScanNever   = refusal{status: 404, message: "no analysis found"}
	codeScanPrivate = refusal{status: 403, message: "Code scanning is not enabled for this repository. Please enable code scanning in the repository settings."}
	denied          = refusal{status: 403, message: "Resource not accessible by integration"}
	broken          = refusal{status: 502, message: "Bad Gateway"}
	rateLimit       = refusal{status: 403, message: "API rate limit exceeded", header: map[string]string{"X-RateLimit-Remaining": "0"}}
)

type refusal struct {
	status  int
	message string
	header  map[string]string
}

// securityFake serves installation repositories and alert listings on top of
// a fakeGitHub, which supplies tokens, ETags and the workflow endpoints.
type securityFake struct {
	*fakeGitHub
	smu sync.Mutex
	// alerts and refuse are keyed by "<repo> <kind>". A listing in neither is
	// an empty 200.
	alerts map[string][]map[string]any
	refuse map[string]refusal
	// refusePage limits a refusal to one page (0 = every page).
	refusePage map[string]int
	queries    []*url.URL
}

const (
	repoA = "octo-org/alpha"
	repoB = "octo-org/beta"
)

func newSecurityFake(t *testing.T, repos ...string) *securityFake {
	f := &securityFake{fakeGitHub: newFakeGitHub(t), alerts: map[string][]map[string]any{},
		refuse: map[string]refusal{}, refusePage: map[string]int{}}
	for _, r := range repos {
		f.repos = append(f.repos, repository{FullName: r, DefaultBranch: "main"})
	}
	return f
}

func (f *securityFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	base, isAlerts := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/alerts")
	i := strings.LastIndex(base, "/")
	if !isAlerts || i < 0 {
		f.fakeGitHub.ServeHTTP(w, r)
		return
	}
	f.smu.Lock()
	defer f.smu.Unlock()
	f.queries = append(f.queries, r.URL)
	key := base[:i] + " " + strings.ReplaceAll(base[i+1:], "-", "_")
	q := r.URL.Query()
	page := max(1, atoi(q.Get("page")))
	if no, ok := f.refuse[key]; ok && (f.refusePage[key] == 0 || f.refusePage[key] == page) {
		for k, v := range no.header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(no.status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": no.message})
		return
	}
	per := atoi(q.Get("per_page"))
	all := f.alerts[key]
	lo, hi := min((page-1)*per, len(all)), min(page*per, len(all))
	if hi < len(all) {
		q.Set("page", strconv.Itoa(page+1))
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next"`, r.Host, r.URL.Path, q.Encode()))
	}
	body, _ := json.Marshal(append([]map[string]any{}, all[lo:hi]...))
	etag := `"` + blobSHA(string(body)+strconv.Itoa(hi)) + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(body)
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func (f *securityFake) set(repo, kind string, alerts ...map[string]any) {
	f.smu.Lock()
	defer f.smu.Unlock()
	f.alerts[repo+" "+kind] = alerts
	delete(f.refuse, repo+" "+kind)
}

func (f *securityFake) deny(repo, kind string, no refusal) {
	f.smu.Lock()
	defer f.smu.Unlock()
	f.refuse[repo+" "+kind] = no
}

var secNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

func depAlert(sev string, created time.Time) map[string]any {
	return map[string]any{"created_at": created, "security_vulnerability": map[string]any{"severity": sev}}
}

func codeAlert(sev any, created time.Time) map[string]any {
	return map[string]any{"created_at": created, "rule": map[string]any{"severity": "warning", "security_severity_level": sev}}
}

func secretAlert(created time.Time) map[string]any {
	return map[string]any{"created_at": created, "secret_type": "leaky_type", "secret": "hunter2-literal"}
}

type securityHarness struct {
	*harness
	s   *Security
	now time.Time
}

func newSecurityHarness(t *testing.T, f *securityFake) *securityHarness {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg, err := config.Parse(strings.NewReader("security_alerts: {enabled: true}"))
	if err != nil {
		t.Fatal(err)
	}
	client := func() *github.Client {
		api, err := github.New(1, 2, testKeyPEM, github.Options{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		return api
	}
	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := &securityHarness{now: secNow}
	h.harness = &harness{logs: logs, gh: f.fakeGitHub, reg: reg, c: New(client(), cfg, log, reg)}
	h.s = NewSecurity(client(), cfg, log, reg)
	h.s.now = func() time.Time { return h.now }
	h.c.AttachSecurity(h.s)
	return h
}

func (h *securityHarness) poll(t *testing.T) {
	t.Helper()
	if err := h.s.Poll(context.Background()); err != nil {
		t.Fatalf("security Poll: %v", err)
	}
}

func openKey(repo, kind, sev string) string {
	return fmt.Sprintf("github_security_open_alerts{kind=%s,repo=%s,severity=%s}", kind, repo, sev)
}

func oldestKey(repo, kind, sev string) string {
	return fmt.Sprintf("github_security_oldest_open_alert_timestamp_seconds{kind=%s,repo=%s,severity=%s}", kind, repo, sev)
}

func statusKey(repo, kind, status string) string {
	return fmt.Sprintf("github_security_scan_status{kind=%s,repo=%s,status=%s}", kind, repo, status)
}

const securityLastPass = "gh_exporter_security_last_poll_success_timestamp_seconds{}"

func TestSecurityCounts(t *testing.T) {
	f := newSecurityFake(t, repoA)
	f.repos = append(f.repos, repository{FullName: "octo-org/old", Archived: true})
	f.set("octo-org/old", "dependabot", depAlert("critical", secNow))
	f.set(repoA, "dependabot", depAlert("high", secNow), depAlert("critical", secNow), depAlert("high", secNow.Add(-9*day)),
		depAlert("someday-new", secNow))
	f.set(repoA, "secret_scanning", secretAlert(secNow), secretAlert(secNow.Add(-day)))
	f.set(repoA, "code_scanning", codeAlert("medium", secNow), codeAlert(nil, secNow))
	h := newSecurityHarness(t, f)
	h.poll(t)

	got := h.series(t)
	assertSeries(t, got, map[string]float64{
		openKey(repoA, "dependabot", "critical"):       1,
		openKey(repoA, "dependabot", "high"):           2,
		openKey(repoA, "dependabot", "medium"):         0,
		openKey(repoA, "dependabot", "low"):            0,
		openKey(repoA, "dependabot", "unrated"):        1,
		oldestKey(repoA, "dependabot", "high"):         float64(secNow.Add(-9 * day).Unix()),
		openKey(repoA, "secret_scanning", "unrated"):   2,
		oldestKey(repoA, "secret_scanning", "unrated"): float64(secNow.Add(-day).Unix()),
		openKey(repoA, "code_scanning", "medium"):      1,
		openKey(repoA, "code_scanning", "unrated"):     1,
		openKey(repoA, "code_scanning", "critical"):    0,
		statusKey(repoA, "dependabot", "ok"):           1,
		statusKey(repoA, "secret_scanning", "ok"):      1,
		statusKey(repoA, "code_scanning", "ok"):        1,
		securityLastPass:                               float64(secNow.Unix()),
	})
	assertAbsent(t, got, oldestKey(repoA, "dependabot", "medium"), openKey(repoA, "secret_scanning", "critical"))
	for k := range got {
		if strings.Contains(k, "octo-org/old") {
			t.Errorf("archived repo has series %s", k)
		}
	}
}

// The literal secret must not be requested, and neither it nor its type may
// surface.
func TestSecuritySecretsStayOut(t *testing.T) {
	f := newSecurityFake(t, repoA)
	f.set(repoA, "secret_scanning", secretAlert(secNow))
	h := newSecurityHarness(t, f)
	h.poll(t)
	f.deny(repoA, "secret_scanning", broken)
	h.poll(t)
	asked := 0
	for _, u := range f.queries {
		if strings.Contains(u.Path, "/secret-scanning/") {
			asked++
			if u.Query().Get("hide_secret") != "true" {
				t.Errorf("request without hide_secret=true: %s", u)
			}
		}
		if u.Query().Get("state") != "open" {
			t.Errorf("request without state=open: %s", u)
		}
	}
	if asked == 0 {
		t.Fatal("no secret scanning request made")
	}
	out := h.logs.String() + fmt.Sprint(h.series(t))
	for _, leak := range []string{"hunter2-literal", "leaky_type", fakeToken} {
		if strings.Contains(out, leak) {
			t.Errorf("logs or metrics contain %q", leak)
		}
	}
}

func TestSecurityPagination(t *testing.T) {
	f := newSecurityFake(t, repoA)
	var alerts []map[string]any
	for i := range 250 {
		alerts = append(alerts, depAlert("low", secNow.Add(-time.Duration(i)*time.Hour)))
	}
	f.set(repoA, "dependabot", alerts...)
	h := newSecurityHarness(t, f)
	h.poll(t)
	assertSeries(t, h.series(t), map[string]float64{
		openKey(repoA, "dependabot", "low"):   250,
		oldestKey(repoA, "dependabot", "low"): float64(secNow.Add(-249 * time.Hour).Unix()),
	})

	// A later page failing must not publish the pages before it as the count.
	f.set(repoA, "dependabot", alerts[:150]...)
	f.deny(repoA, "dependabot", broken)
	f.refusePage[repoA+" dependabot"] = 2
	h.poll(t)
	assertSeries(t, h.series(t), map[string]float64{
		openKey(repoA, "dependabot", "low"):     250,
		statusKey(repoA, "dependabot", "error"): 1,
	})
}

func TestSecurityStatus(t *testing.T) {
	tests := []struct {
		name, kind string
		no         refusal
		want       string
	}{
		{"dependabot off", "dependabot", dependabotOff, "disabled"},
		{"secret scanning off", "secret_scanning", secretsOff, "disabled"},
		{"code scanning never ran", "code_scanning", codeScanNever, "disabled"},
		{"code scanning off, private repo", "code_scanning", codeScanPrivate, "disabled"},
		{"dependabot denied", "dependabot", denied, "denied"},
		{"secret scanning denied", "secret_scanning", denied, "denied"},
		{"code scanning denied", "code_scanning", denied, "denied"},
		{"unfamiliar 403", "dependabot", refusal{status: 403, message: "Nope"}, "denied"},
		{"plain 404", "secret_scanning", refusal{status: 404, message: "Not Found"}, "error"},
		{"server error", "code_scanning", broken, "error"},
		{"server error worded like off", "dependabot", refusal{status: 503, message: dependabotOff.message}, "error"},
		{"server error mentioning a rate limit", "dependabot", refusal{status: 500, message: "secondary rate limit check failed"}, "error"},
		{"denial mentioning a rate limit", "dependabot", refusal{status: 403, message: "Rate limit settings are not accessible"}, "denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSecurityFake(t, repoA)
			f.deny(repoA, tt.kind, tt.no)
			h := newSecurityHarness(t, f)
			h.poll(t)
			got := h.series(t)
			assertSeries(t, got, map[string]float64{statusKey(repoA, tt.kind, tt.want): 1})
			// An unread scanner must not look clean.
			assertAbsent(t, got, "github_security_open_alerts{kind="+tt.kind, statusKey(repoA, tt.kind, "ok"))
			if n := strings.Count(fmt.Sprint(got), "github_security_scan_status{kind="+tt.kind); n != 1 {
				t.Errorf("%d status series for %s, want 1", n, tt.kind)
			}
			// The other scanners of the repo are unaffected.
			for _, sc := range scanners {
				if sc.kind != tt.kind {
					assertSeries(t, got, map[string]float64{statusKey(repoA, sc.kind, "ok"): 1, openKey(repoA, sc.kind, "unrated"): 0})
				}
			}
		})
	}
}

// Losing sight of a scanner keeps its open alerts but withdraws its zeros;
// turning it off removes both; reading it again brings everything back.
func TestSecurityStatusTransitions(t *testing.T) {
	high, low := openKey(repoA, "dependabot", "high"), openKey(repoA, "dependabot", "low")
	old := oldestKey(repoA, "dependabot", "high")
	for _, lost := range []refusal{denied, broken} {
		t.Run(lost.message, func(t *testing.T) {
			f := newSecurityFake(t, repoA)
			f.set(repoA, "dependabot", depAlert("high", secNow))
			h := newSecurityHarness(t, f)
			h.poll(t)
			assertSeries(t, h.series(t), map[string]float64{high: 1, low: 0, old: float64(secNow.Unix())})

			f.deny(repoA, "dependabot", lost)
			h.poll(t)
			h.poll(t)
			got := h.series(t)
			assertSeries(t, got, map[string]float64{high: 1, old: float64(secNow.Unix())})
			assertAbsent(t, got, low, statusKey(repoA, "dependabot", "ok"))
			if n := strings.Count(h.logs.String(), `"level":"WARN"`); n != 1 {
				t.Errorf("%d warnings for one lasting failure, want 1", n)
			}

			f.deny(repoA, "dependabot", dependabotOff)
			h.poll(t)
			got = h.series(t)
			assertSeries(t, got, map[string]float64{statusKey(repoA, "dependabot", "disabled"): 1})
			assertAbsent(t, got, high, low, old)

			f.set(repoA, "dependabot")
			h.poll(t)
			got = h.series(t)
			assertSeries(t, got, map[string]float64{high: 0, low: 0, statusKey(repoA, "dependabot", "ok"): 1})
			assertAbsent(t, got, old, statusKey(repoA, "dependabot", "disabled"))
		})
	}
}

func TestSecurityGoneRepoDropsSeries(t *testing.T) {
	f := newSecurityFake(t, repoA, repoB)
	f.set(repoA, "dependabot", depAlert("critical", secNow))
	h := newSecurityHarness(t, f)
	h.poll(t)
	f.mu.Lock()
	f.repos[0].Archived = true
	f.mu.Unlock()
	h.poll(t)
	got := h.series(t)
	for k := range got {
		if strings.Contains(k, repoA) {
			t.Errorf("series of an archived repo survived: %s", k)
		}
	}
	assertSeries(t, got, map[string]float64{statusKey(repoB, "dependabot", "ok"): 1})
}

// Failures that are not one scanner's end the pass without touching any
// series, and hold the last-pass timestamp back.
func TestSecurityGlobalFailures(t *testing.T) {
	tests := []struct {
		name    string
		disrupt func(f *securityFake, h *securityHarness)
	}{
		{"rate limited", func(f *securityFake, _ *securityHarness) { f.deny(repoA, "dependabot", rateLimit) }},
		{"secondary rate limit by message", func(f *securityFake, _ *securityHarness) {
			f.deny(repoA, "dependabot", refusal{status: 403, message: "You have exceeded a secondary rate limit."})
		}},
		{"auth", func(f *securityFake, _ *securityHarness) {
			f.deny(repoA, "dependabot", refusal{status: 401, message: "Bad credentials"})
		}},
		{"repository listing", func(f *securityFake, _ *securityHarness) { f.fail["/installation/repositories"] = 500 }},
		{"deadline", func(_ *securityFake, h *securityHarness) { h.s.timeout = time.Nanosecond }},
		{"every read fails", func(f *securityFake, _ *securityHarness) {
			for _, r := range []string{repoA, repoB} {
				for _, sc := range scanners {
					f.deny(r, sc.kind, broken)
				}
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSecurityFake(t, repoA, repoB)
			f.set(repoA, "dependabot", depAlert("critical", secNow))
			h := newSecurityHarness(t, f)
			h.poll(t)
			before := h.series(t)
			tt.disrupt(f, h)
			h.now = secNow.Add(time.Hour)
			if err := h.s.Poll(context.Background()); err == nil {
				t.Fatal("Poll succeeded")
			}
			after := h.series(t)
			assertSeries(t, after, map[string]float64{
				securityLastPass:                         float64(secNow.Unix()),
				openKey(repoA, "dependabot", "critical"): 1,
			})
			if tt.name != "every read fails" {
				for k, v := range before {
					if strings.HasPrefix(k, "github_security_") && after[k] != v {
						t.Errorf("%s changed from %v to %v", k, v, after[k])
					}
				}
			}
		})
	}
}

// A security poll in any state of failure leaves the workflow poll, its error
// counters and readiness alone.
func TestSecurityFailureLeavesWorkflowsAlone(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	f := newSecurityFake(t)
	f.fakeGitHub = standardFixture(t, now)
	h := newSecurityHarness(t, f)
	if err := h.c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	workflowMetrics := func() map[string]float64 {
		out := map[string]float64{}
		for k, v := range h.series(t) {
			if strings.HasPrefix(k, "github_workflow_") || strings.HasPrefix(k, "gh_exporter_") && k != securityLastPass {
				out[k] = v
			}
		}
		return out
	}
	before := workflowMetrics()
	for _, no := range []refusal{denied, broken, rateLimit, {status: 401, message: "Bad credentials"}} {
		for _, sc := range scanners {
			f.deny(nightly, sc.kind, no)
		}
		_ = h.s.Poll(context.Background())
		after := workflowMetrics()
		if fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("%s: workflow metrics changed:\nbefore %v\nafter  %v", no.message, before, after)
		}
	}
	if !h.c.Ready() {
		t.Error("readiness lost")
	}
	if err := h.c.Poll(context.Background()); err != nil {
		t.Errorf("workflow poll after security failures: %v", err)
	}
}

// The security client keeps its ETag cache across workflow polls, so an
// unchanged pass is all 304s.
func TestSecurityWarmPassIsNotModified(t *testing.T) {
	f := newSecurityFake(t, repoA, repoB)
	f.set(repoA, "dependabot", depAlert("low", secNow))
	h := newSecurityHarness(t, f)
	h.poll(t)
	if err := h.c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.poll(t)
	var warm struct {
		Requests    int `json:"requests"`
		NotModified int `json:"not_modified"`
	}
	for line := range strings.Lines(h.logs.String()) {
		if strings.Contains(line, "security alert poll complete") {
			if err := json.Unmarshal([]byte(line), &warm); err != nil {
				t.Fatal(err)
			}
		}
	}
	if warm.Requests != 7 || warm.NotModified != 7 { // repo listing + 2 repos x 3 scanners
		t.Errorf("warm pass: %+v, want 7 requests, all not modified", warm)
	}
}

func TestSecurityDue(t *testing.T) {
	h := newSecurityHarness(t, newSecurityFake(t, repoA)) // poll 5m, security 15m
	if !h.s.due() {
		t.Error("first pass not due")
	}
	h.poll(t)
	for _, tt := range []struct {
		after time.Duration
		want  bool
	}{{5 * time.Minute, false}, {10 * time.Minute, false}, {15*time.Minute - time.Second, true}, {20 * time.Minute, true}} {
		h.now = secNow.Add(tt.after)
		if got := h.s.due(); got != tt.want {
			t.Errorf("due after %s = %v, want %v", tt.after, got, tt.want)
		}
	}
}

// Run drives both polls when security alerts are attached.
func TestRunPollsSecurity(t *testing.T) {
	h := newSecurityHarness(t, newSecurityFake(t, repoA))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.c.Run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for h.series(t)[securityLastPass] == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	assertSeries(t, h.series(t), map[string]float64{statusKey(repoA, "dependabot", "ok"): 1})
	if h.series(t)[securityLastPass] == 0 {
		t.Error("Run never completed a security pass")
	}
}

// With the feature off (the default), no security series exists.
func TestSecurityOffByDefault(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	h := newHarness(t, standardFixture(t, now), "")
	if err := h.c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, h.series(t), "github_security_", "gh_exporter_security_")
}
