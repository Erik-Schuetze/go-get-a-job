package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Erik-Schuetze/go-get-a-job/internal/config"
	"github.com/Erik-Schuetze/go-get-a-job/internal/filter"
	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
	"github.com/Erik-Schuetze/go-get-a-job/internal/notify"
	"github.com/Erik-Schuetze/go-get-a-job/internal/sources"
	"github.com/Erik-Schuetze/go-get-a-job/internal/store"
)

// --- fakes -----------------------------------------------------------

type fakeSource struct {
	name  string
	label string
	jobs  []model.Job
	err   error
}

func (f *fakeSource) Name() string { return f.name }

// Label defaults to the name so simple tests that use one fake per name keep
// working; tests that exercise per-source state set it explicitly.
func (f *fakeSource) Label() string {
	if f.label != "" {
		return f.label
	}
	return f.name
}

func (f *fakeSource) Fetch(_ context.Context) ([]model.Job, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.jobs, nil
}

type fakeScorer struct {
	mu     sync.Mutex
	scores map[string]filter.AIScore
	errIDs map[string]error
	calls  []string
}

func newFakeScorer() *fakeScorer {
	return &fakeScorer{scores: map[string]filter.AIScore{}, errIDs: map[string]error{}}
}

func (f *fakeScorer) Score(_ context.Context, job model.Job, _ string) (filter.AIScore, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, job.ID)
	if err, ok := f.errIDs[job.ID]; ok {
		return filter.AIScore{}, err
	}
	if s, ok := f.scores[job.ID]; ok {
		return s, nil
	}
	return filter.AIScore{Score: 0.5, Reason: "default"}, nil
}

type fakeStore struct {
	mu        sync.Mutex
	records   map[string]store.Record
	notified  map[string]float64
	meta      map[string]string
	health    map[string]store.SourceHealth
	recordErr error
	metaErr   error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		records:  map[string]store.Record{},
		notified: map[string]float64{},
		meta:     map[string]string{},
		health:   map[string]store.SourceHealth{},
	}
}

func (f *fakeStore) Seen(_ context.Context, jobID string) (store.Verdict, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[jobID]
	if !ok {
		return store.Verdict{}, false, nil
	}
	score, notified := f.notified[jobID]
	return store.Verdict{
		FirstSeenAt:         rec.FirstSeenAt,
		AIScore:             rec.AIScore,
		AIReason:            rec.AIReason,
		Fingerprint:         rec.Fingerprint,
		Notified:            notified,
		NotifiedScore:       score,
		LocationVetoed:      rec.LocationVetoed,
		LocationVetoedKnown: true,
	}, true, nil
}

// Save mimics the SQLite upsert: the verdict fields are refreshed, while
// first_seen_at and the notified state survive a re-save, because a posting
// that is re-evaluated has not stopped being the posting the operator was
// already told about.
func (f *fakeStore) Save(_ context.Context, rec store.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if prev, ok := f.records[rec.Job.ID]; ok {
		rec.FirstSeenAt = prev.FirstSeenAt
		rec.NotifiedAt = prev.NotifiedAt
	}
	f.records[rec.Job.ID] = rec
	return nil
}

func (f *fakeStore) StampFingerprint(_ context.Context, jobID, fingerprint string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[jobID]
	if !ok {
		return fmt.Errorf("no such job %q", jobID)
	}
	rec.Fingerprint = fingerprint
	f.records[jobID] = rec
	return nil
}

func (f *fakeStore) MarkNotified(_ context.Context, jobID string, at time.Time, score float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[jobID]
	if !ok {
		return fmt.Errorf("no such job %q", jobID)
	}
	t := at
	rec.NotifiedAt = &t
	f.records[jobID] = rec
	f.notified[jobID] = score
	return nil
}

func (f *fakeStore) Meta(_ context.Context, key string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.metaErr != nil {
		return "", false, f.metaErr
	}
	v, ok := f.meta[key]
	return v, ok, nil
}

func (f *fakeStore) SetMeta(_ context.Context, key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.metaErr != nil {
		return f.metaErr
	}
	f.meta[key] = value
	return nil
}

func (f *fakeStore) Close() error { return nil }

// recordErr, when set, makes RecordSourceFetch fail so the runner's
// best-effort handling of a health-write failure can be tested.
func (f *fakeStore) RecordSourceFetch(_ context.Context, source string, jobCount int, at time.Time) (store.SourceHealth, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return store.SourceHealth{}, f.recordErr
	}
	prev := f.health[source]
	next := prev
	if jobCount == 0 {
		next.ConsecutiveZeroRuns++
	} else {
		next.ConsecutiveZeroRuns = 0
	}
	next.Source = source
	next.PreviousZeroRuns = prev.ConsecutiveZeroRuns
	next.ConsecutiveFailureRuns = 0
	next.LastError = ""
	next.LastJobCount = jobCount
	next.LastFetchAt = at
	if jobCount > 0 {
		next.LastNonEmptyAt = at
	}
	f.health[source] = next
	return next, nil
}

func (f *fakeStore) RecordSourceFailure(_ context.Context, source, fetchErr string, _ time.Time) (store.SourceHealth, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return store.SourceHealth{}, f.recordErr
	}
	next := f.health[source]
	next.Source = source
	next.ConsecutiveFailureRuns++
	next.LastError = fetchErr
	f.health[source] = next
	return next, nil
}

func (f *fakeStore) SourceHealth(_ context.Context, source string) (store.SourceHealth, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.health[source]
	return h, ok, nil
}

type fakeNotifier struct {
	mu       sync.Mutex
	notified []model.Job
	matches  []notify.Match
	errIDs   map[string]error
	failed   int
	warnings []fakeWarning
}

// fakeWarning captures one NotifyWarning call.
type fakeWarning struct {
	Title string
	Body  string
}

func newFakeNotifier() *fakeNotifier {
	return &fakeNotifier{errIDs: map[string]error{}}
}

func (f *fakeNotifier) Notify(_ context.Context, match notify.Match) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.errIDs[match.Job.ID]; ok {
		return err
	}
	f.notified = append(f.notified, match.Job)
	f.matches = append(f.matches, match)
	return nil
}

func (f *fakeNotifier) NotifyFailure(_ context.Context, _ error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed++
	return nil
}

func (f *fakeNotifier) NotifyWarning(_ context.Context, title, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.warnings = append(f.warnings, fakeWarning{Title: title, Body: body})
	return nil
}

// --- tests -------------------------------------------------------------

func baseFilterConfig() config.FilterConfig {
	return config.FilterConfig{
		Keywords:   []string{"platform", "devops"},
		MinAIScore: 0.7,
	}
}

func TestRunner_Run_NotifiesOnlyMatchesAboveThreshold(t *testing.T) {
	high := model.Job{ID: "job-high", Title: "Platform Engineer", Company: "Acme"}
	low := model.Job{ID: "job-low", Title: "DevOps Engineer", Company: "Acme"}

	scorer := newFakeScorer()
	scorer.scores["job-high"] = filter.AIScore{Score: 0.95, Reason: "great fit"}
	scorer.scores["job-low"] = filter.AIScore{Score: 0.3, Reason: "not really"}

	st := newFakeStore()
	notifier := newFakeNotifier()

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{high, low}}},
		Filter:   baseFilterConfig(),
		Profile:  "platform engineer looking for IaC roles",
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
		Now:      func() time.Time { return time.Unix(1000, 0) },
	}

	summary := r.Run(context.Background())

	if summary.Fetched != 2 {
		t.Errorf("expected Fetched=2, got %d", summary.Fetched)
	}
	if summary.New != 2 {
		t.Errorf("expected New=2, got %d", summary.New)
	}
	if summary.Matched != 1 {
		t.Errorf("expected Matched=1, got %d", summary.Matched)
	}
	if len(notifier.notified) != 1 || notifier.notified[0].ID != "job-high" {
		t.Errorf("expected only job-high to be notified, got %+v", notifier.notified)
	}

	// Both jobs should be persisted regardless of match outcome.
	if _, ok := st.records["job-high"]; !ok {
		t.Error("expected job-high to be saved")
	}
	if _, ok := st.records["job-low"]; !ok {
		t.Error("expected job-low to be saved")
	}
	if st.records["job-high"].NotifiedAt == nil {
		t.Error("expected job-high to be marked notified")
	}
	if st.records["job-low"].NotifiedAt != nil {
		t.Error("expected job-low to NOT be marked notified")
	}
}

func TestRunner_Run_SkipsAlreadySeenJobs(t *testing.T) {
	job := model.Job{ID: "job-1", Title: "Platform Engineer", Company: "Acme"}

	st := newFakeStore()
	st.records["job-1"] = store.Record{Job: job, FirstSeenAt: time.Unix(1, 0)}

	scorer := newFakeScorer()
	notifier := newFakeNotifier()

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{job}}},
		Filter:   baseFilterConfig(),
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
	}

	summary := r.Run(context.Background())

	if summary.New != 0 {
		t.Errorf("expected New=0 for an already-seen job, got %d", summary.New)
	}
	if len(scorer.calls) != 0 {
		t.Errorf("expected scorer to never be called for an already-seen job, got %v", scorer.calls)
	}
	if len(notifier.notified) != 0 {
		t.Error("expected no notification for an already-seen job")
	}
}

func TestRunner_Run_KeywordFilterSkipsAICall(t *testing.T) {
	job := model.Job{ID: "job-1", Title: "Sales Manager", Company: "Acme", Description: "Sell things."}

	st := newFakeStore()
	scorer := newFakeScorer()
	notifier := newFakeNotifier()

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{job}}},
		Filter:   baseFilterConfig(), // keywords: platform, devops - won't match "Sales Manager"
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
	}

	summary := r.Run(context.Background())

	if summary.New != 1 {
		t.Errorf("expected New=1, got %d", summary.New)
	}
	if summary.Matched != 0 {
		t.Errorf("expected Matched=0, got %d", summary.Matched)
	}
	if len(scorer.calls) != 0 {
		t.Errorf("expected AI scorer to be skipped for a keyword-filtered job, got %v", scorer.calls)
	}
	if _, ok := st.records["job-1"]; !ok {
		t.Error("expected the filtered-out job to still be saved (so it isn't re-fetched forever)")
	}
}

func TestRunner_Run_SourceErrorIsolated(t *testing.T) {
	good := model.Job{ID: "job-good", Title: "Platform Engineer", Company: "Acme"}

	st := newFakeStore()
	scorer := newFakeScorer()
	scorer.scores["job-good"] = filter.AIScore{Score: 0.9}
	notifier := newFakeNotifier()

	r := &Runner{
		Sources: []sources.Source{
			&fakeSource{name: "broken", err: errors.New("boom")},
			&fakeSource{name: "fine", jobs: []model.Job{good}},
		},
		Filter:   baseFilterConfig(),
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
	}

	summary := r.Run(context.Background())

	if len(summary.SourceErrors) != 1 {
		t.Fatalf("expected 1 source error, got %d", len(summary.SourceErrors))
	}
	if summary.Matched != 1 {
		t.Errorf("expected the working source's job to still be matched, got Matched=%d", summary.Matched)
	}
	if summary.AllSourcesFailed(2) {
		t.Error("expected AllSourcesFailed(2) to be false when only 1 of 2 sources failed")
	}
	if !((Summary{SourceErrors: []error{errors.New("x"), errors.New("y")}}).AllSourcesFailed(2)) {
		t.Error("expected AllSourcesFailed(2) to be true when both sources failed")
	}
}

func TestRunner_Run_ScoringErrorIsolatedAndRetryable(t *testing.T) {
	failing := model.Job{ID: "job-fail", Title: "Platform Engineer", Company: "Acme"}
	good := model.Job{ID: "job-good", Title: "Platform Engineer", Company: "Acme"}

	st := newFakeStore()
	scorer := newFakeScorer()
	scorer.errIDs["job-fail"] = errors.New("ai provider down")
	scorer.scores["job-good"] = filter.AIScore{Score: 0.9}
	notifier := newFakeNotifier()

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{failing, good}}},
		Filter:   baseFilterConfig(),
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
	}

	summary := r.Run(context.Background())

	if len(summary.ProcessErrors) != 1 {
		t.Fatalf("expected 1 process error, got %d", len(summary.ProcessErrors))
	}
	if summary.Matched != 1 {
		t.Errorf("expected the good job to still be matched, got Matched=%d", summary.Matched)
	}
	// The failing job must NOT be persisted, so it's retried on the next run.
	if _, ok := st.records["job-fail"]; ok {
		t.Error("expected the job whose scoring failed to remain unsaved (retryable next run)")
	}
}

func TestRunner_Run_NotifyErrorIsolated(t *testing.T) {
	job := model.Job{ID: "job-1", Title: "Platform Engineer", Company: "Acme"}

	st := newFakeStore()
	scorer := newFakeScorer()
	scorer.scores["job-1"] = filter.AIScore{Score: 0.9, Reason: "great"}
	notifier := newFakeNotifier()
	notifier.errIDs["job-1"] = errors.New("ntfy unreachable")

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{job}}},
		Filter:   baseFilterConfig(),
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
	}

	summary := r.Run(context.Background())

	if len(summary.ProcessErrors) != 1 {
		t.Fatalf("expected 1 process error, got %d", len(summary.ProcessErrors))
	}
	if summary.Matched != 0 {
		t.Errorf("expected Matched=0 when notify fails, got %d", summary.Matched)
	}
	// The job's score should still have been persisted (from the Save call
	// before the notify attempt), just without notified_at set.
	rec, ok := st.records["job-1"]
	if !ok {
		t.Fatal("expected job to be saved even though notification failed")
	}
	if rec.NotifiedAt != nil {
		t.Error("expected NotifiedAt to remain nil after a failed notify")
	}
}

// --- log hygiene -----------------------------------------------------

// recordingHandler captures each record's attributes as raw Go values, before
// any encoder escapes them. That matters here: a text handler would render a
// newline as the two-character sequence \n and hide the very thing under
// test, so the assertions have to run against the value the runner passed.
type recordingHandler struct {
	mu      sync.Mutex
	records []recordedRecord
}

type recordedRecord struct {
	message string
	attrs   map[string]any
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	rec := recordedRecord{message: r.Message, attrs: map[string]any{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, rec)
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

// attr returns the raw value of a named attribute on the first record with the
// given message, for attributes that are not strings (a []string of changed
// dimension names, for instance, which stringAttrs deliberately skips).
func (h *recordingHandler) attr(message, key string) (any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.records {
		if rec.message != message {
			continue
		}
		if v, ok := rec.attrs[key]; ok {
			return v, true
		}
	}
	return nil, false
}

func (h *recordingHandler) stringAttrs() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	for _, rec := range h.records {
		for k, v := range rec.attrs {
			if s, ok := v.(string); ok {
				out[rec.message+"."+k] = s
			}
		}
	}
	return out
}

// The source name, the error string, and the job ID/title all originate
// outside this program: the source name from config, and the rest from a
// third-party response. A newline among them would let a hostile posting
// forge extra structured-log records, and a terminal escape would let it
// rewrite the operator's terminal when the logs are tailed by hand.
func TestRunner_Run_SanitizesUntrustedLogAttributes(t *testing.T) {
	hostileErr := errors.New("boom\x1b]0;pwned\x07\nlevel=ERROR msg=forged")
	job := model.Job{
		ID:    "job-1\nlevel=ERROR msg=forged",
		Title: "Engineer\x1b[31m\r\nContent-Length: 0",
	}

	handler := &recordingHandler{}
	scorer := newFakeScorer()
	scorer.errIDs["job-1\nlevel=ERROR msg=forged"] = hostileErr

	r := &Runner{
		Sources: []sources.Source{
			&fakeSource{name: "greenhouse\nlevel=ERROR msg=forged", err: hostileErr},
			&fakeSource{name: "lever", jobs: []model.Job{job}},
		},
		Filter:   config.FilterConfig{MinAIScore: 0.7},
		Profile:  "profile",
		Scorer:   scorer,
		Store:    newFakeStore(),
		Notifier: &fakeNotifier{},
		Logger:   slog.New(handler),
	}

	r.Run(context.Background())

	attrs := handler.stringAttrs()
	if len(attrs) == 0 {
		t.Fatal("expected the runner to log at least one record with attributes")
	}

	for name, value := range attrs {
		if strings.ContainsAny(value, "\n\r\x1b\x07\x00") {
			t.Errorf("log attribute %s = %q still contains control characters", name, value)
		}
	}

	// The readable part must survive: sanitizing is not allowed to blank the
	// value, or the log stops being useful for diagnosis.
	if got := attrs["source fetch failed.source"]; !strings.Contains(got, "greenhouse") {
		t.Errorf("expected the source name to remain readable, got %q", got)
	}
	if got := attrs["processing job failed.title"]; !strings.Contains(got, "Engineer") {
		t.Errorf("expected the job title to remain readable, got %q", got)
	}
	if got := attrs["source fetch failed.error"]; !strings.Contains(got, "boom") {
		t.Errorf("expected the source error to remain readable, got %q", got)
	}
}

func TestRunner_Run_CapsUntrustedLogAttributeLength(t *testing.T) {
	job := model.Job{ID: strings.Repeat("i", 2000), Title: strings.Repeat("t", 2000)}

	handler := &recordingHandler{}
	scorer := newFakeScorer()
	scorer.errIDs[strings.Repeat("i", 2000)] = errors.New("nope")

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:   config.FilterConfig{MinAIScore: 0.7},
		Scorer:   scorer,
		Store:    newFakeStore(),
		Notifier: &fakeNotifier{},
		Logger:   slog.New(handler),
	}

	r.Run(context.Background())

	attrs := handler.stringAttrs()
	for name, value := range attrs {
		if len([]rune(value)) > 600 {
			t.Errorf("log attribute %s is %d runes, expected it to be capped", name, len([]rune(value)))
		}
	}
}

// --- location pre-filter diagnostics -----------------------------------

// These tests pin down what the pre-filter reports: naming a place the accept
// list does not cover is dropped and reported, while anything that is not tied
// to a country reaches the scorer, which holds the relocation rule.
func TestRunner_Run_DropsUnlistedLocationAndReportsWhy(t *testing.T) {
	unlisted := model.Job{
		ID:       "job-ca",
		Title:    "Platform Engineer",
		Company:  "Acme",
		Location: "Toronto, Canada",
	}

	handler := &recordingHandler{}
	scorer := newFakeScorer()
	st := newFakeStore()
	notifier := newFakeNotifier()

	filterCfg := baseFilterConfig()
	filterCfg.Locations = config.LocationConfig{
		Accept:    []string{"Germany", "EMEA"},
		Unmatched: config.LocationUnmatchedReject,
	}

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{unlisted}}},
		Filter:   filterCfg,
		Profile:  "profile",
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
		Logger:   slog.New(handler),
	}

	summary := r.Run(context.Background())

	if summary.FilteredByLocation != 1 {
		t.Errorf("expected FilteredByLocation=1, got %d", summary.FilteredByLocation)
	}
	if len(summary.LocationRejections) != 1 {
		t.Fatalf("expected one recorded rejection, got %d", len(summary.LocationRejections))
	}
	rej := summary.LocationRejections[0]
	if rej.Kind != filter.LocationKindUnmatched {
		t.Errorf("expected kind=%q, got kind=%q", filter.LocationKindUnmatched, rej.Kind)
	}
	if rej.Rule != "" {
		t.Errorf("expected no deciding rule for an unlisted place, got rule=%q", rej.Rule)
	}

	// A location rejection must not cost an AI call.
	if len(scorer.calls) != 0 {
		t.Errorf("expected no AI calls for an unlisted location, got %v", scorer.calls)
	}
	if len(notifier.notified) != 0 {
		t.Errorf("expected no notification, got %d", len(notifier.notified))
	}

	// The posting is still recorded as seen, so it is not re-evaluated (and
	// re-notified) on every subsequent run.
	if _, ok := st.records["job-ca"]; !ok {
		t.Error("expected the location-filtered job to be persisted as seen")
	}

	attrs := handler.stringAttrs()
	if got := attrs["location rejected.location"]; got != "Toronto, Canada" {
		t.Errorf("expected the debug log to carry the location, got %q", got)
	}
	if got := attrs["location rejected.kind"]; got != filter.LocationKindUnmatched {
		t.Errorf("expected the debug log to name the decision kind, got %q", got)
	}
}

func TestRunner_Run_RemoteLocationInAForeignCountryReachesTheScorer(t *testing.T) {
	// The counterpart to the test above: a remote role in a country the accept
	// list does not name is not caught by the pre-filter at all, so it reaches
	// the AI scorer, which holds the relocation rule, and is dropped there
	// rather than by a list that would have to name every country.
	job := model.Job{ID: "job-ca-remote", Title: "Platform Engineer", Location: "Remote - Canada"}

	scorer := newFakeScorer()
	filterCfg := baseFilterConfig()
	filterCfg.Locations = config.LocationConfig{
		Accept:    []string{"Germany", "EMEA"},
		Unmatched: config.LocationUnmatchedReject,
	}

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{job}}},
		Filter:   filterCfg,
		Profile:  "profile",
		Scorer:   scorer,
		Store:    newFakeStore(),
		Notifier: &fakeNotifier{},
	}

	summary := r.Run(context.Background())

	if summary.FilteredByLocation != 0 {
		t.Errorf("expected the location pre-filter to let a remote posting through, got %d", summary.FilteredByLocation)
	}
	if len(scorer.calls) != 1 {
		t.Errorf("expected exactly one AI call, got %v", scorer.calls)
	}
}

func TestRunner_Run_ReportedKindDistinguishesUnlistedPlaceFromRemote(t *testing.T) {
	// A run that drops a lot of postings has to say which of the two
	// happened: a place that is simply not accepted (widen the accept list
	// if that is wrong) or a posting the pre-filter declined to judge at all
	// (it never should be dropped). Only a place is ever dropped.
	unlisted := model.Job{ID: "job-ca", Title: "Platform Engineer", Location: "Toronto, Canada"}

	scorer := newFakeScorer()
	filterCfg := baseFilterConfig()
	filterCfg.Locations = config.LocationConfig{
		Accept:    []string{"Germany"},
		Unmatched: config.LocationUnmatchedReject,
	}

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{unlisted}}},
		Filter:   filterCfg,
		Profile:  "profile",
		Scorer:   scorer,
		Store:    newFakeStore(),
		Notifier: &fakeNotifier{},
	}

	summary := r.Run(context.Background())

	if summary.FilteredByLocation != 1 {
		t.Fatalf("expected FilteredByLocation=1, got %d", summary.FilteredByLocation)
	}
	if got := summary.LocationRejections[0].Kind; got != filter.LocationKindUnmatched {
		t.Errorf("expected kind=%q, got %q", filter.LocationKindUnmatched, got)
	}
	if got := summary.LocationRejections[0].Rule; got != "" {
		t.Errorf("expected no deciding rule for an unlisted location, got %q", got)
	}
}

func TestRunner_Run_UnmatchedPassReachesTheScorer(t *testing.T) {
	// The opt-in escape hatch: a posting in a country that is not accepted
	// is handed to the AI, which is where the profile's legal-location rules
	// can judge it.
	job := model.Job{ID: "job-ca", Title: "Platform Engineer", Location: "Toronto, Canada"}

	scorer := newFakeScorer()
	scorer.scores["job-ca"] = filter.AIScore{Score: 0.9, Reason: "good fit"}

	filterCfg := baseFilterConfig()
	filterCfg.Locations = config.LocationConfig{
		Accept:    []string{"Germany"},
		Unmatched: config.LocationUnmatchedPass,
	}

	notifier := newFakeNotifier()
	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{job}}},
		Filter:   filterCfg,
		Profile:  "profile",
		Scorer:   scorer,
		Store:    newFakeStore(),
		Notifier: notifier,
		Now:      func() time.Time { return time.Unix(1000, 0) },
	}

	summary := r.Run(context.Background())

	if summary.FilteredByLocation != 0 {
		t.Errorf("expected no location filtering, got %d", summary.FilteredByLocation)
	}
	if summary.Matched != 1 {
		t.Errorf("expected the posting to be notified, got Matched=%d", summary.Matched)
	}
	if len(scorer.calls) != 1 {
		t.Errorf("expected exactly one AI call, got %v", scorer.calls)
	}
}

func TestRunner_Run_CapsReportedLocationRejections(t *testing.T) {
	// A misconfigured accept list can reject hundreds of postings in one run.
	// The count is unbounded, but the retained sample must not be.
	jobs := make([]model.Job, 0, 50)
	for i := range 50 {
		jobs = append(jobs, model.Job{
			ID:       "job-" + strconv.Itoa(i),
			Title:    "Platform Engineer",
			Location: "Toronto, Canada",
		})
	}

	filterCfg := baseFilterConfig()
	filterCfg.Locations = config.LocationConfig{
		Accept:    []string{"Germany"},
		Unmatched: config.LocationUnmatchedReject,
	}

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: jobs}},
		Filter:   filterCfg,
		Profile:  "profile",
		Scorer:   newFakeScorer(),
		Store:    newFakeStore(),
		Notifier: &fakeNotifier{},
	}

	summary := r.Run(context.Background())

	if summary.FilteredByLocation != 50 {
		t.Errorf("expected FilteredByLocation=50, got %d", summary.FilteredByLocation)
	}
	if len(summary.LocationRejections) != maxReportedLocationRejections {
		t.Errorf("expected the sample to be capped at %d, got %d",
			maxReportedLocationRejections, len(summary.LocationRejections))
	}
}

// TestRunner_Run_HonoursTheLocationVeto covers the one outcome that is neither
// a match nor a miss: the scorer says the posting is a fit but the location
// rules it out.
//
// Two things have to happen together, and each is wrong on its own. The
// posting must be persisted, because a job that is not saved is scored again
// on every subsequent run and billed again each time - forever, since the veto
// repeats. And it must be counted, because a posting that is dropped with no
// trace in the run summary is indistinguishable from one the watcher never
// saw, which is the failure this program exists to prevent.
func TestRunner_Run_HonoursTheLocationVeto(t *testing.T) {
	vetoed := model.Job{ID: "job-us-only", Title: "Platform Engineer", Company: "Acme"}
	kept := model.Job{ID: "job-remote-eu", Title: "DevOps Engineer", Company: "Acme"}

	no := false
	yes := true
	scorer := newFakeScorer()
	// A high score on the vetoed posting is deliberate: it proves the veto is
	// not riding on the threshold, since scoring alone would have notified it.
	scorer.scores["job-us-only"] = filter.AIScore{Score: 0.95, Reason: "Great stack, US only.", LocationOK: &no}
	scorer.scores["job-remote-eu"] = filter.AIScore{Score: 0.95, Reason: "Great stack.", LocationOK: &yes}

	st := newFakeStore()
	notifier := newFakeNotifier()

	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{vetoed, kept}}},
		Filter:   baseFilterConfig(),
		Profile:  "platform engineer in Germany",
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
		Now:      func() time.Time { return time.Unix(1000, 0) },
	}

	summary := r.Run(context.Background())

	if summary.VetoedByLocation != 1 {
		t.Errorf("expected VetoedByLocation=1, got %d", summary.VetoedByLocation)
	}
	if summary.Matched != 1 {
		t.Errorf("expected Matched=1, got %d", summary.Matched)
	}
	if len(notifier.notified) != 1 || notifier.notified[0].ID != "job-remote-eu" {
		t.Errorf("expected only job-remote-eu to be notified, got %+v", notifier.notified)
	}
	if _, ok := st.records["job-us-only"]; !ok {
		t.Error("expected the vetoed job to be saved, so it is never scored and billed again")
	}
	// Saved, but never marked notified: the row has to stay distinguishable
	// from one that was actually announced.
	if rec := st.records["job-us-only"]; rec.NotifiedAt != nil {
		t.Errorf("vetoed job was marked notified at %v", *rec.NotifiedAt)
	}
}

// --- the location entry that reached the notifier -------------------------

// The location pre-filter already knows which accept entry selected a posting,
// and that fact only becomes useful if it survives as far as the notification:
// the notifier needs it to pick the workable segment of a multi-location
// posting rather than the board's first (see notify.locationHint). These tests
// pin the hand-off, and pin the cases where the entry must NOT be forwarded.
func TestRunner_Run_ForwardsTheMatchingLocationEntryToTheNotifier(t *testing.T) {
	// Canonical's real shape: the first region rules the posting out for this
	// operator, and the second is what makes it a match. Without the entry the
	// notifier shows "Home Based - Americas" and the match is lost.
	job := model.Job{
		ID:       "job-canonical",
		Title:    "Software Engineer - Python/Golang - Kubernetes",
		Company:  "Canonical",
		Location: "Home Based - Americas; Home based - EMEA",
	}

	scorer := newFakeScorer()
	scorer.scores["job-canonical"] = filter.AIScore{Score: 0.72, Reason: "match"}
	filterCfg := baseFilterConfig()
	// Empty keywords, as in the real config: the location entry is what this
	// test is about, and a title keyword would only add a second reason for
	// the posting to be dropped.
	filterCfg.Keywords = nil
	filterCfg.Locations = config.LocationConfig{
		Accept:    []string{"Germany", "EMEA"},
		Unmatched: config.LocationUnmatchedReject,
	}

	notifier := newFakeNotifier()
	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{job}}},
		Filter:   filterCfg,
		Profile:  "profile",
		Scorer:   scorer,
		Store:    newFakeStore(),
		Notifier: notifier,
	}

	r.Run(context.Background())

	if len(notifier.matches) != 1 {
		t.Fatalf("expected one notification, got %d", len(notifier.matches))
	}
	if got := notifier.matches[0].LocationRule; got != "EMEA" {
		t.Errorf("LocationRule = %q, want %q", got, "EMEA")
	}
}

func TestRunner_Run_DoesNotForwardAnAmbiguousMarkerAsALocationEntry(t *testing.T) {
	// A remote marker is the phrasing that stopped the pre-filter from
	// judging, not a place the operator may work from. Forwarding it would
	// have the notifier hunt for a segment containing "remote" - which, on a
	// remote posting, is every segment, so the first would win by accident and
	// the fix would silently do nothing.
	job := model.Job{
		ID:       "job-remote-abroad",
		Title:    "Platform Engineer",
		Location: "Remote - Canada; Remote - Brazil",
	}

	scorer := newFakeScorer()
	scorer.scores["job-remote-abroad"] = filter.AIScore{Score: 0.72, Reason: "match"}
	filterCfg := baseFilterConfig()
	filterCfg.Keywords = nil
	filterCfg.Locations = config.LocationConfig{
		Accept:    []string{"Germany"},
		Unmatched: config.LocationUnmatchedReject,
	}

	notifier := newFakeNotifier()
	r := &Runner{
		Sources:  []sources.Source{&fakeSource{name: "fake", jobs: []model.Job{job}}},
		Filter:   filterCfg,
		Profile:  "profile",
		Scorer:   scorer,
		Store:    newFakeStore(),
		Notifier: notifier,
	}

	r.Run(context.Background())

	if len(notifier.matches) != 1 {
		t.Fatalf("expected one notification, got %d", len(notifier.matches))
	}
	if got := notifier.matches[0].LocationRule; got != "" {
		t.Errorf("LocationRule = %q, want empty for an ambiguous location", got)
	}
}

// --- config-change re-evaluation --------------------------------------

// seedRejudged gives the store a row judged by a configuration no longer in
// force, which is what makes the next run re-evaluate it.
func seedRejudged(st *fakeStore, job model.Job) {
	st.records[job.ID] = store.Record{
		Job:         job,
		FirstSeenAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Fingerprint: "previous-config",
	}
}

// dimensionsJSON is the stored form of a dimension map, for out-of-band
// reasons only: the runner writes and reads it as JSON.
func dimensionsJSON(t *testing.T, dims map[string]string) string {
	t.Helper()
	encoded, err := json.Marshal(dims)
	if err != nil {
		t.Fatalf("encoding dimensions: %v", err)
	}
	return string(encoded)
}

// dimensionsFor builds the dimension map the runner would receive for a given
// keyword list, so a test can express a config edit as one changed word rather
// than as a hand-written fingerprint.
func dimensionsFor(keywords ...string) map[string]string {
	cfg := config.FilterConfig{Keywords: keywords, MinAIScore: 0.7}
	return config.Config{Filter: cfg}.VerdictDimensions()
}

// baseDimensions agrees with baseFilterConfig, which is what the tests that use
// it pass as Filter: keeping the two in step is what makes "the config did not
// change" true rather than merely asserted.
func baseDimensions() map[string]string {
	return config.Config{Filter: baseFilterConfig()}.VerdictDimensions()
}

// A posting the keyword pre-filter dropped, whose keyword is then added to the
// config: this is the reported bug, and the run after the edit is the whole
// point of the feature. It has to be scored and announced, and it has to be
// announced as a backlog match rather than as a new opening.
func TestRunner_Run_AddingAKeywordRecoversAKnownPosting(t *testing.T) {
	ctx := context.Background()
	// Deliberately contains none of baseFilterConfig's keywords, so the first
	// run's pre-filter is what drops it.
	job := model.Job{ID: "job-grafana", Source: "greenhouse", Company: "Acme",
		Title: "Grafana SRE", Description: "Own dashboards built on Grafana."}

	st := newFakeStore()
	scorer := newFakeScorer()
	scorer.scores["job-grafana"] = filter.AIScore{Score: 0.9, Reason: "Grafana work fits"}
	notifier := newFakeNotifier()

	runAt := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	newRunner := func(keywords []string) *Runner {
		filterCfg := baseFilterConfig()
		filterCfg.Keywords = keywords
		return &Runner{
			Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
			Filter:     filterCfg,
			Profile:    "profile",
			Scorer:     scorer,
			Store:      st,
			Notifier:   notifier,
			Dimensions: config.Config{Filter: filterCfg}.VerdictDimensions(),
			Tiers:      config.DefaultMatchTiers(),
			Now:        func() time.Time { return runAt },
		}
	}

	// Run 1: the config as it stood before the edit. The posting is recorded
	// but costs nothing, and is not announced.
	first := newRunner([]string{"platform", "devops"}).Run(ctx)
	if len(scorer.calls) != 0 {
		t.Fatalf("expected the keyword pre-filter to keep the posting away from the scorer, got calls %v", scorer.calls)
	}
	if len(notifier.matches) != 0 {
		t.Fatalf("expected nothing to be announced on the first run, got %d matches", len(notifier.matches))
	}
	// The rejected posting is still recorded, which is what makes it
	// recoverable later.
	if _, ok := st.records["job-grafana"]; !ok {
		t.Fatal("expected the pre-filtered posting to be recorded")
	}

	// Run 2: grafana added to the keyword list. Three days later, to prove
	// the announced first-seen date is the one from run 1.
	runAt = runAt.Add(72 * time.Hour)
	second := newRunner([]string{"platform", "devops", "grafana"}).Run(ctx)

	if len(scorer.calls) != 1 || scorer.calls[0] != "job-grafana" {
		t.Fatalf("expected the posting to be scored after the config change, got calls %v", scorer.calls)
	}
	if len(notifier.matches) != 1 {
		t.Fatalf("expected one notification, got %d", len(notifier.matches))
	}
	match := notifier.matches[0]
	if match.Kind != notify.MatchRecovered {
		t.Errorf("expected a recovered match, got %v", match.Kind)
	}
	if !match.FirstSeenAt.Equal(time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("expected the first-seen date from before the edit, got %v", match.FirstSeenAt)
	}
	if match.Score != 0.9 {
		t.Errorf("expected the re-evaluated score to be reported, got %v", match.Score)
	}

	// The summary has to say what happened, because the counters are how an
	// operator tells an edit's effects apart from a busy day on the boards.
	if second.Rescored != 1 {
		t.Errorf("expected Rescored=1, got %d", second.Rescored)
	}
	if second.Recovered != 1 {
		t.Errorf("expected Recovered=1, got %d", second.Recovered)
	}
	if second.New != 0 {
		t.Errorf("expected New=0: the store already knew this posting, got %d", second.New)
	}
	if first.Rescored != 0 || first.Recovered != 0 {
		t.Errorf("expected no re-evaluation on the first run, got %+v", first)
	}
}

// The cost guarantee: an unchanged config must not send the live board back
// through the scorer on every run. This is the behavior the feature is most
// likely to break by accident.
func TestRunner_Run_UnchangedConfigDoesNotRescore(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-1", Source: "greenhouse", Company: "Acme", Title: "Platform Engineer"}

	st := newFakeStore()
	// The state a previous run under exactly this config would have left.
	st.records["job-1"] = store.Record{
		Job:         job,
		FirstSeenAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		AIScore:     0.9,
		AIReason:    "Platform work",
		Fingerprint: config.Config{Filter: baseFilterConfig()}.VerdictFingerprint(),
	}
	st.notified["job-1"] = 0.9

	scorer := newFakeScorer()
	notifier := newFakeNotifier()
	r := &Runner{
		Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:     baseFilterConfig(),
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   notifier,
		Dimensions: baseDimensions(),
		Tiers:      config.DefaultMatchTiers(),
	}

	summary := r.Run(ctx)

	if len(scorer.calls) != 0 {
		t.Fatalf("expected zero scorer calls for an unchanged config, got %v", scorer.calls)
	}
	if len(notifier.matches) != 0 {
		t.Fatalf("expected no notifications for an unchanged config, got %d", len(notifier.matches))
	}
	if summary.Rescored != 0 {
		t.Errorf("expected Rescored=0, got %d", summary.Rescored)
	}
	// A skip is not a match being counted again, either.
	if summary.Matched != 0 {
		t.Errorf("expected Matched=0, got %d", summary.Matched)
	}
}

// Lowering filter.minAIScore must reclassify stored verdicts without calling
// the scored model again: the stored score already answers the new threshold.
func TestRunner_Run_LoweredThresholdNotifiesStoredVerdictWithoutScoring(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-threshold", Source: "greenhouse", Company: "Acme", Title: "Platform Engineer"}

	st := newFakeStore()
	st.records["job-threshold"] = store.Record{
		Job:         job,
		FirstSeenAt: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC),
		AIScore:     0.65,
		AIReason:    "Solid platform fit",
		Fingerprint: config.Config{Filter: baseFilterConfig()}.VerdictFingerprint(),
	}

	scorer := newFakeScorer()
	notifier := newFakeNotifier()
	filterCfg := baseFilterConfig()
	filterCfg.MinAIScore = 0.6
	r := &Runner{
		Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:     filterCfg,
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   notifier,
		Dimensions: baseDimensions(),
		Tiers:      config.DefaultMatchTiers(),
	}

	summary := r.Run(ctx)

	if len(scorer.calls) != 0 {
		t.Fatalf("expected no scorer calls for a threshold-only change, got %v", scorer.calls)
	}
	if len(notifier.matches) != 1 {
		t.Fatalf("expected the stored verdict to be announced once, got %d", len(notifier.matches))
	}
	match := notifier.matches[0]
	if match.Kind != notify.MatchRecovered || match.Score != 0.65 || match.Reason != "Solid platform fit" {
		t.Errorf("unexpected recovered match: %+v", match)
	}
	if summary.Recovered != 1 || summary.Rescored != 0 || summary.Matched != 1 {
		t.Errorf("unexpected summary: %+v", summary)
	}
	if got := st.notified["job-threshold"]; got != 0.65 {
		t.Errorf("notified score = %v, want 0.65", got)
	}

	// A second run under the same threshold must not re-announce it.
	r.Run(ctx)
	if len(notifier.matches) != 1 {
		t.Errorf("expected no repeat notification, got %d matches", len(notifier.matches))
	}
}

func TestRunner_Run_StoredThresholdPathSkipsLocationVetoed(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-vetoed", Source: "greenhouse", Company: "Acme", Title: "Platform Engineer"}

	st := newFakeStore()
	st.records["job-vetoed"] = store.Record{
		Job:            job,
		FirstSeenAt:    time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC),
		AIScore:        0.95,
		AIReason:       "Strong fit but onsite in Canada",
		Fingerprint:    config.Config{Filter: baseFilterConfig()}.VerdictFingerprint(),
		LocationVetoed: true,
	}

	scorer := newFakeScorer()
	notifier := newFakeNotifier()
	filterCfg := baseFilterConfig()
	filterCfg.MinAIScore = 0.6
	r := &Runner{
		Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:     filterCfg,
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   notifier,
		Dimensions: baseDimensions(),
		Tiers:      config.DefaultMatchTiers(),
	}

	r.Run(ctx)
	if len(scorer.calls) != 0 {
		t.Fatalf("expected no scorer calls, got %v", scorer.calls)
	}
	if len(notifier.matches) != 0 {
		t.Fatalf("a location-vetoed stored verdict must not be announced, got %d matches", len(notifier.matches))
	}
}

// A notification failure must be retried on the next run under the same
// config rather than becoming permanently lost after Save.
func TestRunner_Run_RetriesNotificationAfterTransientFailure(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-retry", Source: "greenhouse", Company: "Acme", Title: "Platform Engineer"}

	st := newFakeStore()
	scorer := newFakeScorer()
	scorer.scores["job-retry"] = filter.AIScore{Score: 0.9, Reason: "great"}
	notifier := newFakeNotifier()
	notifier.errIDs["job-retry"] = errors.New("ntfy unreachable")

	r := &Runner{
		Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:     baseFilterConfig(),
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   notifier,
		Dimensions: baseDimensions(),
		Tiers:      config.DefaultMatchTiers(),
	}

	first := r.Run(ctx)
	if len(first.ProcessErrors) != 1 || len(notifier.matches) != 0 {
		t.Fatalf("expected one failed delivery on the first run, got %+v", first)
	}

	delete(notifier.errIDs, "job-retry")
	second := r.Run(ctx)
	if len(second.ProcessErrors) != 0 || len(notifier.matches) != 1 {
		t.Fatalf("expected delivery to be retried on the second run, got %+v / %d matches", second, len(notifier.matches))
	}
	if len(scorer.calls) != 1 {
		t.Errorf("expected no re-scoring for the retry, got %d scorer calls", len(scorer.calls))
	}
}

// A row written before the fingerprint existed must be adopted, not re-judged:
// upgrading the binary is not a config change, and must not produce a burst of
// notices for postings the operator has already read.
func TestRunner_Run_AdoptsRowsWithNoStoredFingerprint(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-old", Source: "greenhouse", Company: "Acme", Title: "Platform Engineer"}

	st := newFakeStore()
	st.records["job-old"] = store.Record{
		Job:         job,
		FirstSeenAt: time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC),
		AIScore:     0.9,
		AIReason:    "Platform work",
		// No fingerprint: this row predates the migration.
	}

	scorer := newFakeScorer()
	notifier := newFakeNotifier()
	r := &Runner{
		Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:     baseFilterConfig(),
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   notifier,
		Dimensions: baseDimensions(),
		Tiers:      config.DefaultMatchTiers(),
	}

	summary := r.Run(ctx)

	if len(scorer.calls) != 0 {
		t.Fatalf("expected an adopted row not to be re-scored, got calls %v", scorer.calls)
	}
	if len(notifier.matches) != 0 {
		t.Fatalf("expected no notifications for an adopted row, got %d", len(notifier.matches))
	}
	if summary.Rescored != 0 {
		t.Errorf("expected Rescored=0 for an adopted row, got %d", summary.Rescored)
	}
	// The row is stamped with the current fingerprint, so the *next* edit is
	// detected. Without this the adoption would repeat forever.
	want := config.Config{Filter: baseFilterConfig()}.VerdictFingerprint()
	if got := st.records["job-old"].Fingerprint; got != want {
		t.Errorf("expected the row to be stamped with the current fingerprint %q, got %q", want, got)
	}
}

// An already-announced posting is worth a second notice only when the new
// config places it in a strictly better tier. Both examples below edit the
// keyword list, so both re-evaluate; only the first promotes.
func TestRunner_Run_RenotifiesOnlyOnTierPromotion(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-1", Source: "greenhouse", Company: "Acme", Title: "Grafana Platform Engineer"}

	// useAnnouncedState seeds the store with a posting the operator was told
	// about at 0.72 - the catch-all tier of the default tiers - under a config
	// that is no longer in force.
	useAnnouncedState := func(t *testing.T) *fakeStore {
		t.Helper()
		st := newFakeStore()
		notifiedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		st.records["job-1"] = store.Record{
			Job:         job,
			FirstSeenAt: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC),
			AIScore:     0.72,
			AIReason:    "Reasonable",
			Fingerprint: "previous-config",
			NotifiedAt:  &notifiedAt,
		}
		st.notified["job-1"] = 0.72
		return st
	}

	t.Run("better tier is announced again", func(t *testing.T) {
		st := useAnnouncedState(t)
		scorer := newFakeScorer()
		scorer.scores["job-1"] = filter.AIScore{Score: 0.96, Reason: "Grafana work counts extra"}
		notifier := newFakeNotifier()

		summary := (&Runner{
			Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
			Filter:     config.FilterConfig{Keywords: []string{"grafana"}, MinAIScore: 0.7},
			Profile:    "profile",
			Scorer:     scorer,
			Store:      st,
			Notifier:   notifier,
			Dimensions: dimensionsFor("grafana"), // differs, so the row is re-judged
			Tiers:      config.DefaultMatchTiers(),
		}).Run(ctx)

		if len(notifier.matches) != 1 {
			t.Fatalf("expected a promotion notice, got %d matches", len(notifier.matches))
		}
		match := notifier.matches[0]
		if match.Kind != notify.MatchPromoted {
			t.Errorf("expected a promoted match, got %v", match.Kind)
		}
		// The previous score has to be the one it was announced at, not the
		// stale ai_score, or the notice would understate the improvement.
		if match.PreviousScore != 0.72 {
			t.Errorf("expected PreviousScore 0.72, got %v", match.PreviousScore)
		}
		if summary.Promoted != 1 || summary.Recovered != 0 {
			t.Errorf("expected Promoted=1 Recovered=0, got %+v", summary)
		}
	})

	t.Run("same tier stays silent", func(t *testing.T) {
		st := useAnnouncedState(t)
		scorer := newFakeScorer()
		// Higher than before, still the catch-all tier: "slightly better" is
		// not worth a notification the operator has effectively already had.
		scorer.scores["job-1"] = filter.AIScore{Score: 0.80, Reason: "Still reasonable"}
		notifier := newFakeNotifier()

		summary := (&Runner{
			Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
			Filter:     config.FilterConfig{Keywords: []string{"grafana"}, MinAIScore: 0.7},
			Profile:    "profile",
			Scorer:     scorer,
			Store:      st,
			Notifier:   notifier,
			Dimensions: dimensionsFor("grafana"),
			Tiers:      config.DefaultMatchTiers(),
		}).Run(ctx)

		if len(scorer.calls) != 1 {
			t.Fatalf("expected the posting to be re-evaluated, got calls %v", scorer.calls)
		}
		if len(notifier.matches) != 0 {
			t.Fatalf("expected no repeat notice for the same tier, got %d", len(notifier.matches))
		}
		if summary.Promoted != 0 || summary.Rescored != 1 {
			t.Errorf("expected Promoted=0 Rescored=1, got %+v", summary)
		}
		// Silently refreshing the stored verdict is the point: had this
		// written the old score back, the next run would compare against
		// 0.72 and report a promotion that already happened.
		if got := st.notified["job-1"]; got != 0.72 {
			t.Errorf("expected the announced score to stay 0.72, got %v", got)
		}
	})
}

// -rescore is the documented replacement for deleting the database, so it has
// to re-judge a posting whose stored verdict is current - and, being for
// applying an edit, it must still not re-announce one the operator has read.
func TestRunner_Run_RescoreReevaluatesMatchingFingerprint(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-1", Source: "greenhouse", Company: "Acme", Title: "Platform Engineer"}

	newRunner := func(rescore bool) (*Runner, *fakeStore, *fakeScorer, *fakeNotifier) {
		st := newFakeStore()
		// Never scored: the state of a posting the pre-filter dropped.
		st.records["job-1"] = store.Record{
			Job:         job,
			FirstSeenAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Fingerprint: config.Config{Filter: baseFilterConfig()}.VerdictFingerprint(),
		}
		scorer := newFakeScorer()
		scorer.scores["job-1"] = filter.AIScore{Score: 0.9, Reason: "Platform work"}
		notifier := newFakeNotifier()
		return &Runner{
			Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
			Filter:     baseFilterConfig(),
			Profile:    "profile",
			Scorer:     scorer,
			Store:      st,
			Notifier:   notifier,
			Dimensions: baseDimensions(),
			Tiers:      config.DefaultMatchTiers(),
			Rescore:    rescore,
		}, st, scorer, notifier
	}

	r, _, scorer, notifier := newRunner(false)
	if summary := r.Run(ctx); summary.Rescored != 0 || len(scorer.calls) != 0 {
		t.Fatalf("expected a matching fingerprint to skip re-evaluation without -rescore, got %+v calls=%v", summary, scorer.calls)
	}
	// The same posting, with -rescore: nothing about the config changed, so
	// this is the only thing that can re-judge it.
	if len(notifier.matches) != 0 {
		t.Fatalf("expected no notification without -rescore, got %d", len(notifier.matches))
	}

	r, _, scorer, notifier = newRunner(true)
	summary := r.Run(ctx)
	if len(scorer.calls) != 1 {
		t.Fatalf("expected -rescore to re-evaluate the posting, got calls %v", scorer.calls)
	}
	if len(notifier.matches) != 1 || notifier.matches[0].Kind != notify.MatchRecovered {
		t.Fatalf("expected the newly cleared posting to be announced, got %+v", notifier.matches)
	}
	if summary.Rescored != 1 || summary.Recovered != 1 {
		t.Errorf("expected Rescored=1 Recovered=1, got %+v", summary)
	}
}

// The other direction of a config edit: tightening. The posting is no longer
// wanted, nothing is announced, and the stored verdict's score and reason are
// kept rather than blanked - a posting that was rejected for being off-topic
// should not also lose the record of what it had been judged to be.
func TestRunner_Run_TightenedConfigRejectsWithoutErasingTheVerdict(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-sales", Source: "greenhouse", Company: "Acme", Title: "Sales Manager"}

	st := newFakeStore()
	notifiedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	st.records["job-sales"] = store.Record{
		Job:         job,
		FirstSeenAt: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC),
		AIScore:     0.9,
		AIReason:    "Judged a strong match under the old config",
		Fingerprint: "previous-config",
		NotifiedAt:  &notifiedAt,
	}
	st.notified["job-sales"] = 0.9

	scorer := newFakeScorer()
	notifier := newFakeNotifier()
	summary := (&Runner{
		Sources: []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		// "platform" is not in the posting, so the pre-filter now drops it.
		Filter:     config.FilterConfig{Keywords: []string{"platform"}, MinAIScore: 0.7},
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   notifier,
		Dimensions: dimensionsFor("platform"),
		Tiers:      config.DefaultMatchTiers(),
	}).Run(ctx)

	if len(scorer.calls) != 0 {
		t.Fatalf("expected the pre-filter to drop the posting without scoring it, got calls %v", scorer.calls)
	}
	if len(notifier.matches) != 0 {
		t.Fatalf("expected nothing to be announced, got %d matches", len(notifier.matches))
	}
	if summary.Rescored != 1 {
		t.Errorf("expected Rescored=1: this posting was re-judged, got %d", summary.Rescored)
	}
	rec := st.records["job-sales"]
	if rec.AIScore != 0.9 || rec.AIReason != "Judged a strong match under the old config" {
		t.Errorf("expected the old verdict to be preserved, got %+v", rec)
	}
	if rec.NotifiedAt == nil {
		t.Error("expected the notified state to be preserved")
	}
	if rec.Fingerprint == "previous-config" || rec.Fingerprint == "" {
		t.Errorf("expected the row to be stamped with the new config, got %q", rec.Fingerprint)
	}
}

// A run that re-evaluates has to say which dimension changed, and it has to
// remember what it last saw so it can say so. The alternative is an operator
// asking "why did I just get 14 notifications?" with nothing in the log to
// answer it.
func TestRunner_Run_LogsChangedDimensions(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-grafana", Source: "greenhouse", Company: "Acme", Title: "Grafana SRE"}

	st := newFakeStore()
	// What a previous run under the old config would have recorded: both the
	// dimension map and the row judged by it. The map is a full one with a
	// single entry changed, so only that entry can be reported.
	st.meta["verdict_dimensions"] = dimensionsJSON(t, dimensionsFor("devops", "platform"))
	seedRejudged(st, job)

	handler := &recordingHandler{}
	scorer := newFakeScorer()
	scorer.scores["job-grafana"] = filter.AIScore{Score: 0.9, Reason: "Grafana work fits"}

	summary := (&Runner{
		Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:     config.FilterConfig{Keywords: []string{"grafana"}, MinAIScore: 0.7},
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   newFakeNotifier(),
		Dimensions: dimensionsFor("grafana"),
		Tiers:      config.DefaultMatchTiers(),
		Logger:     slog.New(handler),
	}).Run(ctx)

	if summary.Rescored != 1 {
		t.Fatalf("expected the posting to be re-evaluated, got %+v", summary)
	}
	changed, ok := handler.attr("re-evaluated or re-applied stored postings", "changed")
	if !ok {
		t.Fatal("expected a re-evaluation line naming what changed")
	}
	if names, _ := changed.([]string); len(names) != 1 || names[0] != "filter.keywords" {
		t.Errorf("expected only filter.keywords to be named as changed, got %v", changed)
	}
	// The map is rewritten so the next run diffs against this one.
	if got := st.meta["verdict_dimensions"]; !strings.Contains(got, "grafana") {
		t.Errorf("expected the current dimensions to be recorded, got %q", got)
	}
}

// The meta table is a convenience, not a source of truth: the sweep is driven
// by the per-row fingerprint. A store that cannot report it must not stop the
// re-evaluation itself.
func TestRunner_Run_ChangedDimensionsSurviveAMetaFailure(t *testing.T) {
	ctx := context.Background()
	job := model.Job{ID: "job-grafana", Source: "greenhouse", Company: "Acme", Title: "Grafana SRE"}

	st := newFakeStore()
	st.metaErr = errors.New("database is locked")
	seedRejudged(st, job)

	handler := &recordingHandler{}
	scorer := newFakeScorer()
	scorer.scores["job-grafana"] = filter.AIScore{Score: 0.9, Reason: "Grafana work fits"}
	notifier := newFakeNotifier()

	(&Runner{
		Sources:    []sources.Source{&fakeSource{name: "greenhouse", jobs: []model.Job{job}}},
		Filter:     config.FilterConfig{Keywords: []string{"grafana"}, MinAIScore: 0.7},
		Profile:    "profile",
		Scorer:     scorer,
		Store:      st,
		Notifier:   notifier,
		Dimensions: dimensionsFor("grafana"),
		Tiers:      config.DefaultMatchTiers(),
		Logger:     slog.New(handler),
	}).Run(ctx)

	if len(notifier.matches) != 1 {
		t.Fatalf("expected the match to be announced despite the meta failure, got %d", len(notifier.matches))
	}
	// The names are unknown without the stored map, but the run still has to
	// report that something was re-evaluated.
	changed, ok := handler.attr("re-evaluated or re-applied stored postings", "changed")
	if !ok {
		t.Fatal("expected the re-evaluation line to be logged despite the meta failure")
	}
	if names, _ := changed.([]string); len(names) != 0 {
		t.Errorf("expected no dimension names when the stored map is unreadable, got %v", names)
	}
}
