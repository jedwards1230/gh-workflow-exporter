package collector

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/jedwards1230/gh-workflow-exporter/internal/config"
	"github.com/jedwards1230/gh-workflow-exporter/internal/github"
)

// Values of the `status` label of github_security_scan_status.
const (
	scanOK       = "ok"
	scanDisabled = "disabled"
	scanDenied   = "denied"
	scanError    = "error"
)

// severityUnrated labels alerts GitHub gives no security severity: every
// secret scanning alert, and code scanning findings of non-security rules.
const severityUnrated = "unrated"

var ratedSeverities = []string{"critical", "high", "medium", "low"}

// scanner is one kind of GitHub security alert.
type scanner struct {
	kind string
	// path is the listing below /repos/{owner}/{repo}/, query included.
	path string
	// permission is the App permission it needs, for log messages.
	permission string
	// severities always get a series after a successful read, zero or not.
	severities []string
	// off holds lower-case fragments of the messages GitHub refuses with when
	// the scanner is off or was never set up. The status code cannot tell
	// that from a missing permission: both can be a 403.
	off []string
}

var scanners = []scanner{
	{
		kind:       "dependabot",
		path:       "dependabot/alerts?state=open&per_page=100",
		permission: "Dependabot alerts: read",
		severities: append(slices.Clone(ratedSeverities), severityUnrated),
		off:        []string{"dependabot alerts are disabled", "dependabot alerts are not available"},
	},
	{
		kind: "secret_scanning",
		// hide_secret keeps the literal secrets out of the response, so they
		// never reach this process or its ETag cache.
		path:       "secret-scanning/alerts?state=open&per_page=100&hide_secret=true",
		permission: "Secret scanning alerts: read",
		severities: []string{severityUnrated},
		off:        []string{"secret scanning is disabled", "secret scanning is not enabled"},
	},
	{
		kind:       "code_scanning",
		path:       "code-scanning/alerts?state=open&per_page=100",
		permission: "Code scanning alerts: read",
		severities: append(slices.Clone(ratedSeverities), severityUnrated),
		off: []string{"no analysis found", "code scanning is not enabled",
			"advanced security must be enabled", "code security must be enabled"},
	},
}

// Security polls the open security alerts of every repository in the
// installation. It is separate from the workflow poll: own client, own
// deadline, own metrics. Nothing it meets changes a workflow metric, the poll
// error counters or readiness.
//
// Poll must not be called concurrently.
type Security struct {
	api     API
	log     *slog.Logger
	now     func() time.Time
	every   time.Duration
	slack   time.Duration
	timeout time.Duration
	last    time.Time // start of the last pass

	// repos is keyed by lower-cased repo name.
	repos map[string]*securityRepo

	// mu makes the three vecs change as a unit for a scrape (see locked).
	mu       sync.RWMutex
	open     *prometheus.GaugeVec
	oldest   *prometheus.GaugeVec
	status   *prometheus.GaugeVec
	lastPass prometheus.Gauge
}

type securityRepo struct {
	name   string
	status map[string]string // kind -> status last emitted
	// alerting holds the {kind, severity} pairs last read as non-zero.
	alerting map[[2]string]bool
}

// NewSecurity returns a Security that registers its metrics on reg. api must
// not be shared with a Collector: ETag cache eviction works per client.
func NewSecurity(api API, cfg *config.Config, log *slog.Logger, reg prometheus.Registerer) *Security {
	s := &Security{
		api:   api,
		log:   log,
		now:   time.Now,
		every: cfg.SecurityInterval(),
		// Passes start on poll ticks; without slack a tick a few
		// milliseconds early would push the pass back a whole poll.
		slack: cfg.Interval() / 2,
		// Half a poll interval, so a hanging pass cannot starve the
		// workflow poll that shares the loop.
		timeout: cfg.Interval() / 2,
		repos:   map[string]*securityRepo{},
		open: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "github_security_open_alerts",
			Help: "Open security alerts by scanner kind and severity. Zeros are exported only for scanners that were read successfully; see github_security_scan_status for the others.",
		}, []string{"repo", "kind", "severity"}),
		oldest: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "github_security_oldest_open_alert_timestamp_seconds",
			Help: "Creation time of the oldest open alert. Absent when there is none.",
		}, []string{"repo", "kind", "severity"}),
		status: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "github_security_scan_status",
			Help: "1 for the outcome of the last read of a scanner's alerts: ok, disabled (off or never set up), denied (the App may not read them) or error.",
		}, []string{"repo", "kind", "status"}),
		lastPass: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gh_exporter_security_last_poll_success_timestamp_seconds",
			Help: "Unix time at the end of the last security alert pass that reached every repository; 0 until one has.",
		}),
	}
	for _, v := range []*prometheus.GaugeVec{s.open, s.oldest, s.status} {
		reg.MustRegister(locked{mu: &s.mu, c: v})
	}
	reg.MustRegister(s.lastPass)
	return s
}

// due reports whether the next pass should start now.
func (s *Security) due() bool {
	return s.last.IsZero() || s.now().Sub(s.last) >= s.every-s.slack
}

// Poll runs one pass over every repository and scanner. A failure that is not
// one scanner's own (auth, rate limit, deadline, repository listing) ends the
// pass: repositories not reached keep their series, and lastPass stands still.
func (s *Security) Poll(parent context.Context) error {
	start := s.now()
	s.last = start
	ctx, cancel := context.WithTimeout(parent, s.timeout)
	defer cancel()
	s.api.BeginPoll()

	conclusive, reads, err := s.pass(ctx)
	if err == nil {
		// Only a complete pass has touched every cache entry still in use.
		s.api.EndPoll()
		if reads > 0 && conclusive == 0 {
			err = errors.New("every read failed")
		}
	}
	stats := s.api.TakeStats()
	attrs := []any{"requests", stats.Requests, "not_modified", stats.NotModified, "repos", len(s.repos),
		"duration", s.now().Sub(start).Round(time.Millisecond).String()}
	if err != nil {
		if parent.Err() == nil {
			s.log.Warn("security alert poll failed; earlier values are kept", append(attrs, "err", err)...)
		}
		return err
	}
	s.lastPass.Set(float64(s.now().UnixNano()) / 1e9)
	s.log.Info("security alert poll complete", attrs...)
	return nil
}

// pass returns how many reads it made and how many had an outcome other than
// scanError.
func (s *Security) pass(ctx context.Context) (conclusive, reads int, err error) {
	all, err := listRepos(ctx, s.api)
	if err != nil {
		return 0, 0, err
	}
	var active []string
	visible := map[string]bool{}
	for _, r := range all {
		if !r.Archived {
			active = append(active, r.FullName)
			visible[r.FullName] = true
		}
	}
	s.forget(visible)
	for _, repo := range active {
		for _, sc := range scanners {
			found, err := s.read(ctx, repo, sc)
			if err != nil && (ctx.Err() != nil || isGlobal(err)) {
				return conclusive, reads, err
			}
			reads++
			status := scanOK
			if err != nil {
				status = classify(sc, err)
			}
			if status != scanError {
				conclusive++
			}
			s.emit(repo, sc, status, found, err)
		}
	}
	return conclusive, reads, nil
}

// bucket sums up the open alerts of one severity.
type bucket struct {
	count  int
	oldest time.Time
}

// securityAlert is the only part of an alert that is decoded. Nothing that
// says what or where the alert is may be added: it could end up in a label
// or a log line.
type securityAlert struct {
	CreatedAt     time.Time `json:"created_at"`
	Vulnerability struct {
		Severity string `json:"severity"`
	} `json:"security_vulnerability"`
	Rule struct {
		Severity string `json:"security_severity_level"`
	} `json:"rule"`
}

func (a securityAlert) severity() string {
	for _, v := range []string{a.Vulnerability.Severity, a.Rule.Severity} {
		if v = strings.ToLower(v); slices.Contains(ratedSeverities, v) {
			return v
		}
	}
	return severityUnrated
}

// read lists every open alert of one scanner. It returns nothing on any
// error, so a failure on a later page cannot pass for a low count.
func (s *Security) read(ctx context.Context, repo string, sc scanner) (map[string]bucket, error) {
	found := map[string]bucket{}
	for next := repoPath(repo) + "/" + sc.path; next != ""; {
		res, err := s.api.Get(ctx, next)
		if err != nil {
			return nil, err
		}
		var page []securityAlert
		op := "decoding " + sc.kind + " alerts of " + repo
		if err := github.Decode(res.Body, &page, op); err != nil {
			return nil, err
		}
		for _, a := range page {
			if a.CreatedAt.IsZero() {
				return nil, &github.Error{Kind: github.KindParse, Op: op, Err: errors.New("alert without created_at")}
			}
			sev := a.severity()
			b := found[sev]
			b.count++
			if b.oldest.IsZero() || a.CreatedAt.Before(b.oldest) {
				b.oldest = a.CreatedAt
			}
			found[sev] = b
		}
		next = res.Next
	}
	return found, nil
}

// isGlobal reports whether err concerns every request, not one scanner.
func isGlobal(err error) bool {
	return github.IsRateLimited(err) || github.IsMint(err) || github.KindOf(err) == github.KindAuth ||
		// A secondary limit does not always carry the headers IsRateLimited
		// looks for. GitHub's wording: "exceeded a secondary rate limit".
		github.StatusOf(err) == http.StatusForbidden &&
			strings.Contains(strings.ToLower(github.Message(err)), "secondary rate limit")
}

// classify turns a refused read into a status. Only a 403 or 404 with a
// message known to mean "off" counts as disabled, because that drops the
// scanner's series; any other 403 is a denial and everything else an error, so
// an unfamiliar answer is reported as a blind spot, not hidden.
func classify(sc scanner, err error) string {
	if st := github.StatusOf(err); st != http.StatusForbidden && st != http.StatusNotFound {
		return scanError
	}
	msg := strings.ToLower(github.Message(err))
	for _, off := range sc.off {
		if strings.Contains(msg, off) {
			return scanDisabled
		}
	}
	if github.StatusOf(err) == http.StatusForbidden {
		return scanDenied
	}
	return scanError
}

// emit publishes the outcome of one read.
//
//   - ok: every severity of the scanner, explicit zeros included.
//   - disabled: no alert series; GitHub no longer tracks any.
//   - denied, error: alerts already known stay, since nothing says they were
//     fixed. Zeros go, since nothing says the repo is still clean.
func (s *Security) emit(repo string, sc scanner, status string, found map[string]bucket, err error) {
	key := strings.ToLower(repo)
	r := s.repos[key]
	if r == nil {
		r = &securityRepo{name: repo, status: map[string]string{}, alerting: map[[2]string]bool{}}
		s.repos[key] = r
	}
	prev := r.status[sc.kind]
	r.status[sc.kind] = status

	s.mu.Lock()
	for _, sev := range sc.severities {
		id := [2]string{sc.kind, sev}
		b := found[sev]
		switch status {
		case scanOK:
			s.open.WithLabelValues(repo, sc.kind, sev).Set(float64(b.count))
			if b.count > 0 {
				s.oldest.WithLabelValues(repo, sc.kind, sev).Set(float64(b.oldest.Unix()))
			} else {
				s.oldest.DeleteLabelValues(repo, sc.kind, sev)
			}
			r.alerting[id] = b.count > 0
		case scanDisabled:
			s.open.DeleteLabelValues(repo, sc.kind, sev)
			s.oldest.DeleteLabelValues(repo, sc.kind, sev)
			delete(r.alerting, id)
		default:
			if !r.alerting[id] {
				s.open.DeleteLabelValues(repo, sc.kind, sev)
			}
		}
	}
	if prev != "" && prev != status {
		s.status.DeleteLabelValues(repo, sc.kind, prev)
	}
	s.status.WithLabelValues(repo, sc.kind, status).Set(1)
	s.mu.Unlock()

	if prev == status {
		return // logged when it changed
	}
	attrs := []any{"repo", repo, "kind", sc.kind, "status", status, "previous", prev}
	switch status {
	case scanDenied:
		s.log.Warn("security alerts not readable; does the App have the permission?",
			append(attrs, "permission", sc.permission, "err", err)...)
	case scanError:
		s.log.Warn("reading security alerts failed", append(attrs, "err", err)...)
	default:
		s.log.Debug("security scanner status", attrs...)
	}
}

// forget drops every series of repos that are gone, archived, renamed or no
// longer granted. Only call it after a successful listing.
func (s *Security) forget(visible map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range s.repos {
		if visible[r.name] {
			continue
		}
		for _, v := range []*prometheus.GaugeVec{s.open, s.oldest, s.status} {
			v.DeletePartialMatch(prometheus.Labels{"repo": r.name})
		}
		delete(s.repos, k)
	}
}
