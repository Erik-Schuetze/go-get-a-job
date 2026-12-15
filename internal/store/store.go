// Package store persists what has already been processed, so repeated
// CronJob runs neither re-score nor re-notify about the same posting under
// the same configuration.
//
// What is remembered per posting is the verdict *and* the fingerprint of the
// configuration that produced it. A posting is therefore skipped only while
// the config that judged it is still in force; when the fingerprint changes -
// a keyword added, the profile rewritten - the posting is re-judged instead,
// because the old verdict answers a question the operator has since changed.
// The score threshold is applied to stored verdicts without re-scoring.
package store

import (
	"context"
	"time"

	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
)

// Record is a persisted row describing the outcome of processing one job.
type Record struct {
	Job         model.Job
	FirstSeenAt time.Time
	AIScore     float64
	AIReason    string
	// Fingerprint identifies the configuration that produced AIScore, and is
	// empty for a row written before fingerprints existed (see Verdict).
	Fingerprint string
	// LocationVetoed records whether the AI scorer ruled the posting out on
	// location. It is persisted so a threshold re-classification, which does
	// not call the scorer again, still knows not to announce a vetoed posting.
	LocationVetoed bool
	// NotifiedAt is nil until MarkNotified has been called for this job.
	NotifiedAt *time.Time
}

// Verdict is what the store remembers about one posting's last judgment: the
// verdict itself, whether it was announced, and which configuration produced
// it.
type Verdict struct {
	FirstSeenAt time.Time
	AIScore     float64
	AIReason    string

	// Fingerprint identifies the configuration that produced this verdict.
	// It is empty for a row written before fingerprints existed, which the
	// runner adopts as current rather than treating as changed - upgrading
	// the program must not announce a backlog the operator never asked to
	// see again.
	Fingerprint string

	// Notified reports whether this posting has already been announced.
	Notified bool

	// LocationVetoed reports whether the AI scorer explicitly ruled this
	// posting out on location when it produced AIScore.
	LocationVetoed bool

	// LocationVetoedKnown is false for rows written before the veto flag was
	// persisted. Such rows must not be re-announced from a stored score on a
	// threshold change because their veto state is unknown.
	LocationVetoedKnown bool

	// NotifiedScore is the score at the moment the posting was announced,
	// kept separately from AIScore because AIScore keeps moving - a
	// re-evaluation may lower it - while the only question a later
	// re-evaluation asks is whether the posting has improved on what the
	// operator was already told.
	NotifiedScore float64
}

// SourceHealth is what the store remembers about one configured source's
// recent fetch history, so the runner can tell a source that is briefly empty
// from one that has quietly died.
type SourceHealth struct {
	// Source is the source's stable label (see sources.Source.Label).
	Source string

	// ConsecutiveZeroRuns is how many runs in a row this source has
	// returned zero postings, counting the fetch just recorded.
	ConsecutiveZeroRuns int

	// PreviousZeroRuns is the streak before the fetch just recorded. It
	// exists so a caller can tell a crossing into the alert zone from a
	// continuing streak without a second query - which matters because the
	// difference between those two is whether an alert should be sent.
	PreviousZeroRuns int

	// ConsecutiveFailureRuns is how many runs in a row this source's fetch
	// has failed, counting the failure just recorded. A successful fetch
	// resets it; a failed fetch leaves the zero-posting streak untouched.
	ConsecutiveFailureRuns int

	// LastError is the most recent fetch error, cleared on the next
	// successful fetch. Empty when the last fetch succeeded.
	LastError string

	// LastJobCount is how many postings the most recent successful fetch
	// returned.
	LastJobCount int

	// LastFetchAt is when the most recent successful fetch happened.
	LastFetchAt time.Time

	// LastNonEmptyAt is when this source last returned at least one posting,
	// for the whole recorded history. Zero if it never has. This is what
	// makes a warning actionable: "silent for 3 runs" is ambiguous, whereas
	// "silent since 2026-03-01" is not.
	LastNonEmptyAt time.Time
}

// Store persists which jobs have already been processed.
type Store interface {
	// Seen returns the verdict recorded for a job, or ok=false when the job
	// has never been recorded. A recorded posting is not necessarily skipped:
	// the caller decides from Verdict.Fingerprint whether the stored verdict
	// still answers the configuration in force.
	Seen(ctx context.Context, jobID string) (Verdict, bool, error)

	// Save records the outcome of processing a job, whether or not it
	// ultimately triggered a notification. Called once per job, after the
	// keyword/AI pipeline has run on it.
	Save(ctx context.Context, rec Record) error

	// StampFingerprint records that the verdict already stored for jobID was
	// produced by the configuration identified by fingerprint, leaving the
	// verdict, the first-seen date and the notified state untouched.
	//
	// It exists so that a posting can be marked as answered by the current
	// configuration without pretending to have a new score for it. Rebuilding
	// the row through Save instead would mean writing a score of zero over a
	// score the operator may still want to read.
	StampFingerprint(ctx context.Context, jobID, fingerprint string) error

	// MarkNotified stamps a previously-saved job as notified at the given
	// time, and records the score it was announced with.
	MarkNotified(ctx context.Context, jobID string, at time.Time, score float64) error

	// RecordSourceFetch records the result of one successful fetch of one
	// source and returns that source's health afterwards.
	//
	// A failed fetch is tracked separately by RecordSourceFailure: it did
	// not "return zero postings", so it must not advance the empty-board
	// streak, but a source that keeps failing is still a gap worth warning
	// about after the same consecutive-run threshold.
	RecordSourceFetch(ctx context.Context, source string, jobCount int, at time.Time) (SourceHealth, error)

	// RecordSourceFailure records one failed fetch of one source and returns
	// that source's health afterwards. The error text is stored for the
	// warning body; a subsequent successful fetch clears it.
	RecordSourceFailure(ctx context.Context, source, fetchErr string, at time.Time) (SourceHealth, error)

	// SourceHealth returns the recorded health for one source, or ok=false
	// if it has never been fetched successfully.
	SourceHealth(ctx context.Context, source string) (SourceHealth, bool, error)

	// Meta returns the value stored under key, or ok=false if it has never
	// been written. It holds small pieces of run-to-run state that are not
	// per-posting, such as the config dimensions the last run evaluated.
	Meta(ctx context.Context, key string) (string, bool, error)

	// SetMeta stores value under key, replacing any previous value.
	SetMeta(ctx context.Context, key, value string) error

	// Close releases any underlying resources (e.g. the database handle).
	Close() error
}
