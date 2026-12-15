// Package runner orchestrates a single end-to-end pass of the go-get-a-job
// pipeline: fetch from every configured source, dedupe against the
// store, apply the keyword pre-filter, score with AI, persist the
// outcome, and notify on matches above threshold.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/Erik-Schuetze/go-get-a-job/internal/config"
	"github.com/Erik-Schuetze/go-get-a-job/internal/filter"
	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
	"github.com/Erik-Schuetze/go-get-a-job/internal/notify"
	"github.com/Erik-Schuetze/go-get-a-job/internal/sanitize"
	"github.com/Erik-Schuetze/go-get-a-job/internal/sources"
	"github.com/Erik-Schuetze/go-get-a-job/internal/store"
)

// Runner wires together all the pipeline stages. Every dependency is an
// interface (or a plain value), so tests can substitute fakes for
// sources, the AI scorer, the store, and the notifier.
type Runner struct {
	Sources  []sources.Source
	Filter   config.FilterConfig
	Profile  string
	Scorer   filter.Scorer
	Store    store.Store
	Notifier notify.Notifier
	// Guard tunes the outbound-request limits and the dead-source detector.
	// The zero value disables the dead-source detector (see GuardConfig);
	// request limits are applied by sources.ConfigureClient, not here.
	Guard config.GuardConfig

	// Dimensions are the parts of the configuration that decide whether a
	// posting qualifies (see config.Config.VerdictDimensions). They are
	// fingerprinted and stamped on every row the run judges, so a posting is
	// re-judged when the configuration that produced its stored verdict is no
	// longer in force - which is what makes adding a keyword apply to
	// postings the watcher has already seen.
	//
	// A nil map means fingerprinting is off: every posting that has been seen
	// is skipped, exactly as before this existed. A caller that populates it
	// gets the fingerprint derived here rather than supplying one separately,
	// so the value stamped on a row and the value compared against it cannot
	// drift apart.
	Dimensions map[string]string

	// Tiers is the score-to-presentation mapping, read here for one purpose:
	// deciding whether a re-evaluated posting has moved into a better tier
	// than the one it was announced at, which is the only condition under
	// which an already-announced posting is announced again.
	Tiers []config.MatchTier

	// Rescore forces every fetched posting through the pre-filter and the
	// scorer regardless of its stored fingerprint. It is the explicit "apply
	// my config edit to what you already know" switch, replacing the old
	// advice to delete the database.
	//
	// It deliberately does not force re-announcement: the notification rules
	// still apply, so it cannot re-broadcast the whole board by accident.
	Rescore bool

	// Logger defaults to slog.Default() if nil.
	Logger *slog.Logger
	// Now defaults to time.Now if nil; overridable for deterministic tests.
	Now func() time.Time
}

// Summary reports what happened during a single Run.
type Summary struct {
	Fetched       int
	New           int
	Matched       int
	SourceErrors  []error
	ProcessErrors []error

	// FilteredByLocation counts postings dropped by the location
	// pre-filter, which under the whitelist model means an unmatched
	// location only: one that names a place the accept list does not cover.
	// It is reported separately from the keyword pre-filter because a
	// too-narrow accept list is invisible otherwise: the run simply looks
	// like a quiet day.
	FilteredByLocation int

	// LocationRejections names the first few location rejections, for an
	// end-of-run summary. Bounded so a misconfigured accept list cannot turn
	// the log into a wall of text.
	LocationRejections []LocationRejection

	// VetoedByLocation counts postings the AI scorer explicitly ruled out on
	// location. They are saved but not notified. Reported for the same
	// reason FilteredByLocation is: without a count, a run that vetoed
	// everything looks exactly like a run that found nothing.
	VetoedByLocation int

	// SilentSources lists sources that crossed the dead-source threshold on
	// this run (or are due a repeat reminder). A run with matches *and*
	// entries here is normal and expected: one board going quiet says
	// nothing about the others.
	SilentSources []SilentSource

	// Rescored counts postings whose stored verdict was produced by a
	// configuration no longer in force, and which were therefore run through
	// the pre-filter and the scorer again. They are not new: the store
	// already knew about them.
	Rescored int

	// Recovered counts postings that a re-evaluation announced for the first
	// time - the backlog an edit to the config promoted into view.
	Recovered int

	// Promoted counts postings announced a second time because a
	// re-evaluation placed them in a better tier than the one they were
	// originally announced at.
	Promoted int
}

// LocationRejection describes one posting dropped by the location
// pre-filter, sanitized for logging.
type LocationRejection struct {
	Company  string
	Title    string
	Location string
	Rule     string
	Kind     string
}

// maxReportedLocationRejections bounds Summary.LocationRejections.
const maxReportedLocationRejections = 10

// maxSourceFetchConcurrency bounds how many sources are fetched at once.
// Fetching is network-bound and each host is paced independently by the HTTP
// client, so overlapping a handful of boards hides their latency without
// turning a large config into an unbounded fan-out. Scores, SQLite writes,
// and notifications are still processed by the single Run goroutine.
const maxSourceFetchConcurrency = 8

// AllSourcesFailed reports whether every configured source failed to
// fetch - a signal that something is systemically wrong (e.g. no network),
// as opposed to one flaky board among several.
func (s Summary) AllSourcesFailed(totalSources int) bool {
	return totalSources > 0 && len(s.SourceErrors) == totalSources
}

// Run executes a single end-to-end pass across all configured sources.
// Per-source and per-job errors are collected and logged rather than
// aborting the whole run: a single flaky source or one bad AI call should
// never prevent notifying about everything else that succeeded. Both
// error categories are also self-healing - a job that failed to fully
// process is never marked as seen, so it's simply retried on the next run.
func (r *Runner) Run(ctx context.Context) Summary {
	var summary Summary
	logger := r.logger()
	now := r.now()
	runAt := now()

	// Resolved once for the whole run. Every posting is judged against the
	// same fingerprint, and that is the point: it identifies the
	// configuration this run's verdicts belong to.
	fingerprint := r.fingerprint()

	// Fetch sources concurrently so one slow or throttled board cannot hold
	// up the others. Results are processed by this goroutine only, so the
	// AI scorer, SQLite store, and notifier remain single-threaded.
	type sourceFetchResult struct {
		index int
		name  string
		label string
		jobs  []model.Job
		err   error
	}
	results := make(chan sourceFetchResult, len(r.Sources))
	sem := make(chan struct{}, maxSourceFetchConcurrency)
	for i, src := range r.Sources {
		go func(i int, src sources.Source) {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results <- sourceFetchResult{index: i, name: src.Name(), label: src.Label(), err: ctx.Err()}
				return
			}
			defer func() { <-sem }()
			jobs, err := src.Fetch(ctx)
			results <- sourceFetchResult{index: i, name: src.Name(), label: src.Label(), jobs: jobs, err: err}
		}(i, src)
	}

	// One entry per configured source, successful or failed, kept in config
	// order for health recording. Failed fetches are tracked separately from
	// empty successes, but both feed the health guard so a source failing
	// every run is reported after the same consecutive-run threshold instead
	// of only appearing in the logs.
	fetches := make([]sourceFetch, len(r.Sources))

	for received := 0; received < len(r.Sources); received++ {
		res := <-results
		if res.err != nil {
			logger.Error("source fetch failed", "source", sanitize.SingleLine(res.name, 120), "error", sanitize.SingleLine(res.err.Error(), 500))
			summary.SourceErrors = append(summary.SourceErrors, fmt.Errorf("%s: %w", res.name, res.err))
			fetches[res.index] = sourceFetch{label: res.label, err: res.err}
			continue
		}
		summary.Fetched += len(res.jobs)
		fetches[res.index] = sourceFetch{label: res.label, count: len(res.jobs)}

		for _, job := range res.jobs {
			processRes, err := r.processJob(ctx, job, runAt, fingerprint)
			if err != nil {
				// The ID and title come from the ATS response. Structured
				// logs are the one place where a newline from a hostile
				// posting could be mistaken for a new record, so both are
				// collapsed to a single line before they're written.
				logger.Error("processing job failed",
					"job", sanitize.SingleLine(job.ID, 120),
					"title", sanitize.SingleLine(job.Title, 200),
					"error", sanitize.SingleLine(err.Error(), 500),
				)
				summary.ProcessErrors = append(summary.ProcessErrors, fmt.Errorf("%s: %w", job.ID, err))
				continue
			}
			if processRes.isNew {
				summary.New++
			}
			if processRes.matched {
				summary.Matched++
			}
			if processRes.rescored {
				summary.Rescored++
			}
			if processRes.recovered {
				summary.Recovered++
			}
			if processRes.promoted {
				summary.Promoted++
			}
			if processRes.locationVetoed {
				summary.VetoedByLocation++
			}
			if processRes.locationRejected {
				recordLocationRejection(logger, &summary, job, processRes.location)
			}
		}
	}

	// Recorded before the summary line so the log reports the health guard's
	// verdict in the same record as the counts it is easy to compare it
	// against.
	summary.SilentSources = r.recordSourceHealth(ctx, logger, fetches, runAt)

	// Read before the run's own dimensions are recorded: the diff has to be
	// against the configuration the stored verdicts were last judged by.
	changed := r.recordDimensions(ctx, logger)

	logger.Info("run complete",
		"fetched", summary.Fetched,
		"new", summary.New,
		"matched", summary.Matched,
		"rescored", summary.Rescored,
		"recovered", summary.Recovered,
		"promoted", summary.Promoted,
		"filtered_by_location", summary.FilteredByLocation,
		"vetoed_by_location", summary.VetoedByLocation,
		"source_errors", len(summary.SourceErrors),
		"process_errors", len(summary.ProcessErrors),
		"silent_sources", len(summary.SilentSources),
	)

	// A batch of notices is alarming when nothing in the log explains it, so
	// the run that produced one says so in the same place an operator would
	// look for it.
	if summary.Rescored > 0 || summary.Recovered > 0 || summary.Promoted > 0 {
		logger.Info("re-evaluated or re-applied stored postings",
			"rescored", summary.Rescored,
			"recovered", summary.Recovered,
			"promoted", summary.Promoted,
			"changed", changed,
			"forced", r.Rescore,
		)
	}

	if len(summary.LocationRejections) > 0 {
		logger.Info("location-filtered postings",
			"count", summary.FilteredByLocation,
			"showing_up_to", maxReportedLocationRejections,
			"sample", summary.LocationRejections,
		)
	}

	r.notifySilentSources(ctx, logger, summary.SilentSources)

	return summary
}

// workableLocationRule returns the configured location entry that selected a
// posting, or "" when no entry did.
//
// The distinction that matters is Kind, not Rule: an accept entry names a place
// the operator may work from, while an ambiguous marker is only the phrasing
// that stopped the pre-filter from judging ("remote", "n a", "distributed").
// Those are the opposite of a place, and forwarding one would send the notifier
// looking for a segment containing the word "remote" - which, on a remote
// posting, is every segment of it.
func workableLocationRule(decision filter.LocationDecision) string {
	if decision.Kind != filter.LocationKindAccept {
		return ""
	}
	return decision.Rule
}

// recordLocationRejection logs one location rejection at debug level and
// keeps a bounded sample for the end-of-run summary. The rule and kind are
// included because the useful question - "why did this Germany-based search
// drop a posting?" - needs the entry that matched, not just the fact of a
// rejection.
func recordLocationRejection(logger *slog.Logger, summary *Summary, job model.Job, decision filter.LocationDecision) {
	summary.FilteredByLocation++

	rejection := LocationRejection{
		Company:  sanitize.SingleLine(job.Company, 200),
		Title:    sanitize.SingleLine(job.Title, 200),
		Location: sanitize.SingleLine(job.Location, 200),
		Rule:     sanitize.SingleLine(decision.Rule, 200),
		Kind:     decision.Kind,
	}
	if len(summary.LocationRejections) < maxReportedLocationRejections {
		summary.LocationRejections = append(summary.LocationRejections, rejection)
	}

	logger.Debug("location rejected",
		"company", rejection.Company,
		"title", rejection.Title,
		"location", rejection.Location,
		"rule", rejection.Rule,
		"kind", rejection.Kind,
	)
}

// processResult is what processJob reports back to Run.
type processResult struct {
	isNew bool
	// matched reports whether the job resulted in a delivered notification.
	matched bool
	// locationVetoed reports whether the AI scorer explicitly ruled the job
	// out on location. The job is still saved (so it is not re-scored and
	// re-billed while this config stands) but deliberately not notified.
	locationVetoed bool
	// locationRejected reports whether the location pre-filter - not the
	// keyword pre-filter - dropped the job.
	locationRejected bool
	// location is the location decision, meaningful when locationRejected
	// is set.
	location filter.LocationDecision

	// rescored reports whether the stored verdict was discarded and the job
	// re-judged because the configuration that produced it had changed.
	rescored bool
	// recovered reports whether a re-evaluation announced a posting that had
	// previously been seen but never announced.
	recovered bool
	// promoted reports whether a re-evaluation announced a posting that had
	// already been announced, because it now lands in a better tier.
	promoted bool
}

// processJob handles a single fetched job end to end: dedup check,
// keyword pre-filter, AI scoring, persistence, and (if it clears the
// threshold) notification. It reports whether the job was new (i.e. not
// already recorded from a prior run), what the run should count it as, and
// whether it resulted in a delivered notification.
//
// fingerprint identifies the configuration judging this run; see
// Runner.Dimensions.
func (r *Runner) processJob(ctx context.Context, job model.Job, now time.Time, fingerprint string) (processResult, error) {
	verdict, seen, err := r.Store.Seen(ctx, job.ID)
	if err != nil {
		return processResult{}, fmt.Errorf("checking seen status: %w", err)
	}

	// A row written before fingerprints existed carries an empty one. It is
	// adopted as current rather than treated as changed, because upgrading
	// the program must not announce a backlog the operator never asked to see
	// again. The cost of that choice is one documented caveat: a config edit
	// made *before* switching to this version is not honoured, and -rescore
	// is the way to apply it.
	adopted := seen && verdict.Fingerprint == ""

	// The verdict on file was produced by a configuration that is no longer
	// in force, so it answers a question the operator has changed. Everything
	// else - same configuration, or no fingerprinting configured at all -
	// keeps the original early return and its zero AI cost.
	//
	// adopted is excluded explicitly: an empty stored fingerprint is the
	// absence of a config on record, not a different one, and treating it as
	// a difference would make upgrading the binary the very burst of notices
	// the adopt rule exists to prevent.
	reeval := r.Rescore || (seen && !adopted && verdict.Fingerprint != fingerprint)

	if seen && !reeval {
		if adopted {
			if fingerprint != "" {
				// The one write this path makes, and the thing that makes the
				// *next* change detectable.
				if err := r.Store.StampFingerprint(ctx, job.ID, fingerprint); err != nil {
					return processResult{}, fmt.Errorf("stamping adopted job: %w", err)
				}
			}
			return processResult{}, nil
		}

		// The AI verdict is still current, but the threshold is cheap to
		// apply to it. A posting that was previously below minAIScore, or
		// whose notification failed transiently, is announced now without
		// calling the model again - which is what makes a threshold edit take
		// effect without re-scoring the whole live board.
		if !verdict.Notified && verdict.LocationVetoedKnown && !verdict.LocationVetoed && verdict.AIScore >= r.Filter.MinAIScore {
			location := filter.MatchLocation(job, r.Filter.Locations)
			if location.Passed && filter.KeywordMatch(job, r.Filter.Keywords) {
				return r.notifyStored(ctx, job, verdict, location, now)
			}
		}
		return processResult{}, nil
	}

	res := processResult{
		isNew:    !seen,
		rescored: seen && reeval,
	}
	rec := store.Record{Job: job, FirstSeenAt: now, Fingerprint: fingerprint}
	if seen {
		// The row keeps the date it was first seen, which is what tells the
		// operator that a recovered match comes from the backlog rather than
		// from this morning's postings.
		rec.FirstSeenAt = verdict.FirstSeenAt
	}

	// Resolved once, before the pre-filter, because two separate decisions
	// need it and they must agree: the pre-filter consults the verdict, and
	// the notification needs the entry that matched so it can show the
	// segment of a multi-location posting that is actually workable rather
	// than the board's first guess.
	location := filter.MatchLocation(job, r.Filter.Locations)

	// A rejection is attributed to the location rules rather than to the
	// keyword list, because without that attribution a too-narrow accept
	// list is invisible in the logs.
	if !filter.Passes(job, r.Filter) {
		if err := r.saveRejected(ctx, rec, seen); err != nil {
			return processResult{}, fmt.Errorf("saving filtered-out job: %w", err)
		}

		if !location.Passed {
			res.locationRejected = true
			res.location = location
		}
		return res, nil
	}

	score, err := r.Scorer.Score(ctx, job, r.Profile)
	if err != nil {
		// Deliberately not saved: leaving the job unseen means it's
		// retried next run instead of silently dropped after a transient
		// AI-provider hiccup.
		return processResult{}, fmt.Errorf("scoring job: %w", err)
	}
	rec.AIScore = score.Score
	rec.AIReason = score.Reason
	rec.LocationVetoed = score.VetoesLocation()

	if err := r.Store.Save(ctx, rec); err != nil {
		return processResult{}, fmt.Errorf("saving scored job: %w", err)
	}

	if score.VetoesLocation() {
		// Saved above, so this posting is never scored again; simply not
		// announced. Counted, not discarded silently - an unannounced drop
		// with no trace in the run summary is indistinguishable from the
		// watcher having missed the posting, which is the one failure this
		// program exists to prevent.
		res.locationVetoed = true
		return res, nil
	}

	if score.Score < r.Filter.MinAIScore {
		return res, nil
	}

	kind := notify.MatchNew
	switch {
	case verdict.Notified:
		// Already announced once. A second notice has to earn the
		// interruption, and it earns it only by having become a materially
		// better match than the one the operator was told about. Without
		// that rule, changing a keyword would re-broadcast everything the
		// config still matches - the behaviour that makes deleting the
		// database a bad workaround.
		if !config.MatchTierImproves(r.Tiers, score.Score, verdict.NotifiedScore) {
			return res, nil
		}
		res.promoted = true
		kind = notify.MatchPromoted
	case res.rescored:
		// Seen before, never announced, and the re-evaluation is what
		// brought it forward: the backlog the edit was supposed to reveal.
		res.recovered = true
		kind = notify.MatchRecovered
	}

	if err := r.Notifier.Notify(ctx, notify.Match{
		Job:     job,
		Score:   score.Score,
		Reason:  score.Reason,
		Signals: score.Signals,
		// Only an accept entry names a place the operator may work from; an
		// ambiguous marker ("remote") names the opposite of a place, and
		// passing it on would have the notifier hunt for a segment holding
		// the word "remote" - which is every segment of a remote posting.
		LocationRule: workableLocationRule(location),
		Kind:         kind,
		FirstSeenAt:  rec.FirstSeenAt,
		// The score it was announced at, not the score it has now: that is
		// what makes a promotion legible as a promotion.
		PreviousScore: verdict.NotifiedScore,
	}); err != nil {
		return processResult{}, fmt.Errorf("sending notification: %w", err)
	}
	if err := r.Store.MarkNotified(ctx, job.ID, now, score.Score); err != nil {
		return processResult{}, fmt.Errorf("marking notified: %w", err)
	}

	res.matched = true
	return res, nil
}

// notifyStored delivers a match from a stored verdict without calling the
// scorer. It is the path a lowered minAIScore and a retried failed
// notification both take: the score and reason are already known, so the only
// work left is applying the current pre-filter/location rule and publishing
// the match. MarkNotified stamps the stored score, so the same row cannot be
// announced again under the same configuration.
func (r *Runner) notifyStored(ctx context.Context, job model.Job, verdict store.Verdict, location filter.LocationDecision, now time.Time) (processResult, error) {
	if err := r.Notifier.Notify(ctx, notify.Match{
		Job:          job,
		Score:        verdict.AIScore,
		Reason:       verdict.AIReason,
		LocationRule: workableLocationRule(location),
		Kind:         notify.MatchRecovered,
		FirstSeenAt:  verdict.FirstSeenAt,
	}); err != nil {
		return processResult{}, fmt.Errorf("sending notification: %w", err)
	}
	if err := r.Store.MarkNotified(ctx, job.ID, now, verdict.AIScore); err != nil {
		return processResult{}, fmt.Errorf("marking notified: %w", err)
	}
	return processResult{matched: true, recovered: true}, nil
}

// saveRejected records that the pre-filter dropped a posting.
//
// A posting that already has a verdict keeps it. Its score and reason are
// still the last thing known about it, and Save carries the zero value for
// them on this path, so writing it would erase the record of why the posting
// was once interesting. Only the fingerprint moves, which is enough to stop
// it being re-judged until the configuration changes again.
func (r *Runner) saveRejected(ctx context.Context, rec store.Record, seen bool) error {
	if !seen {
		return r.Store.Save(ctx, rec)
	}
	// Nothing to record when fingerprinting is off, and writing the empty
	// value would erase a stamp that is still meaningful.
	if rec.Fingerprint == "" {
		return nil
	}
	return r.Store.StampFingerprint(ctx, rec.Job.ID, rec.Fingerprint)
}

// metaKeyVerdictDimensions is where the run's verdict dimensions are kept, so
// the next run can name what changed instead of only knowing that something
// did.
const metaKeyVerdictDimensions = "verdict_dimensions"

// recordDimensions returns the verdict dimensions that differ from the ones on
// file in the store, and records the current ones for the next run.
//
// It is observability, not logic: the sweep is driven entirely by the
// per-posting fingerprint, so a failure to read or write this record costs the
// explanation line and nothing else - which is why every failure here is a
// debug-level log rather than an error the run reports.
func (r *Runner) recordDimensions(ctx context.Context, logger *slog.Logger) []string {
	if len(r.Dimensions) == 0 {
		return nil
	}

	var changed []string
	stored, ok, err := r.Store.Meta(ctx, metaKeyVerdictDimensions)
	switch {
	case err != nil:
		logger.Debug("reading recorded config dimensions failed", "error", sanitize.SingleLine(err.Error(), 500))
	case !ok:
		// Nothing on file - the first run to record any. A change cannot be
		// named from a baseline that does not exist.
	default:
		var before map[string]string
		if err := json.Unmarshal([]byte(stored), &before); err != nil {
			logger.Debug("recorded config dimensions are unreadable", "error", sanitize.SingleLine(err.Error(), 500))
		} else {
			changed = config.ChangedVerdictDimensions(before, r.Dimensions)
		}
	}

	// Written on every run, not only on one that re-evaluated something: the
	// record has to describe the configuration the stored verdicts were last
	// judged by, so that the next edit is measured against it. Writing it only
	// after a sweep would leave the first edit after installing unattributed.
	if encoded, err := json.Marshal(r.Dimensions); err != nil {
		logger.Debug("encoding config dimensions failed", "error", sanitize.SingleLine(err.Error(), 500))
	} else if err := r.Store.SetMeta(ctx, metaKeyVerdictDimensions, string(encoded)); err != nil {
		logger.Debug("recording config dimensions failed", "error", sanitize.SingleLine(err.Error(), 500))
	}

	return changed
}

// fingerprint identifies the configuration this run's verdicts belong to, or
// "" when the runner was not given the dimensions to compute one.
func (r *Runner) fingerprint() string {
	if len(r.Dimensions) == 0 {
		return ""
	}
	return config.FingerprintOf(r.Dimensions)
}

func (r *Runner) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

func (r *Runner) now() func() time.Time {
	if r.Now != nil {
		return r.Now
	}
	return time.Now
}
