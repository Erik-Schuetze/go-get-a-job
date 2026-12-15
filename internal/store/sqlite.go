package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
	id                  TEXT PRIMARY KEY,
	source              TEXT NOT NULL,
	company             TEXT NOT NULL,
	title               TEXT NOT NULL,
	location            TEXT,
	url                 TEXT,
	first_seen_at       TEXT NOT NULL,
	ai_score            REAL NOT NULL DEFAULT 0,
	ai_reason           TEXT,
	notified_at         TEXT,
	verdict_fingerprint TEXT,
	notified_score      REAL NOT NULL DEFAULT 0,
	location_vetoed     INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS source_health (
	source                  TEXT PRIMARY KEY,
	consecutive_zero_runs   INTEGER NOT NULL DEFAULT 0,
	consecutive_failure_runs INTEGER NOT NULL DEFAULT 0,
	last_job_count          INTEGER NOT NULL DEFAULT 0,
	last_fetch_at           TEXT NOT NULL,
	last_non_empty_at       TEXT,
	last_error              TEXT
);

CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// addedJobColumns are the columns that a database created by an earlier
// version does not have, in the order they were introduced. Each is added on
// open when missing, so a database from any previous release converges on the
// current shape without losing a row.
var addedJobColumns = []struct {
	name       string
	definition string
}{
	// verdict_fingerprint is nullable rather than NOT NULL DEFAULT '' so
	// that "written before fingerprints existed" stays distinguishable from
	// "judged by this configuration". The runner treats the first as current
	// and the second as a fact.
	{"verdict_fingerprint", "TEXT"},
	{"notified_score", "REAL NOT NULL DEFAULT 0"},
	{"location_vetoed", "INTEGER"},
}

// addedSourceHealthColumns mirrors addedJobColumns for the source_health
// table, so a database created by an earlier version gains the failure streak
// columns on open.
var addedSourceHealthColumns = []struct {
	name       string
	definition string
}{
	{"consecutive_failure_runs", "INTEGER NOT NULL DEFAULT 0"},
	{"last_error", "TEXT"},
}

// currentUserVersion is bumped whenever the schema changes, so a future
// version has something to branch on rather than having to infer the shape of
// an old database from its columns.
//
// Version 2: verdict_fingerprint stopped covering filter.minAIScore, and
// location_vetoed was added so threshold re-classification can skip vetoed
// postings.
const currentUserVersion = 2

// SQLiteStore is a Store backed by a local SQLite file, using a pure-Go
// driver (modernc.org/sqlite) so the binary needs no cgo/cross-compile
// toolchain to build a small, static container image.
type SQLiteStore struct {
	db *sql.DB
}

// OpenSQLite opens (creating the file and any parent directories if
// necessary) the SQLite database at path and ensures the schema exists. The
// context bounds the initial schema statement.
func OpenSQLite(ctx context.Context, path string) (*SQLiteStore, error) {
	if dir := filepath.Dir(path); dir != "." {
		// 0700 rather than 0755: the database is the operator's own
		// job-search history, and nothing outside this container has any
		// reason to traverse into it.
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating store directory %q: %w", dir, err)
		}
		// Tighten a directory that already exists with looser permissions.
		// Best-effort: when the path is a mounted volume root the mount
		// point is owned by root and cannot be chmodded by the (non-root)
		// process, which is fine because the volume's own permissions
		// already govern access there.
		_ = os.Chmod(dir, 0o700) //nolint:gosec // G302: directories need the execute bit; 0700 is owner-only
	}

	if err := ensurePrivateFile(path); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite database %q: %w", path, err)
	}

	// A CronJob run is a single process; capping at one connection avoids
	// "database is locked" errors entirely rather than just reducing
	// their likelihood under SQLite's single-writer model.
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("creating schema: %w", err)
	}

	if err := migrate(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &SQLiteStore{db: db}, nil
}

// migrate brings a database created by an earlier version up to the current
// shape.
//
// CREATE TABLE IF NOT EXISTS is a no-op on a database that already has the
// table, so a schema change would otherwise apply only to fresh databases and
// leave every existing installation with a missing column. Every step here is
// additive and idempotent: adding a column is the only kind of change that can
// be applied to a populated table without rewriting or dropping it, which is
// what keeps an operator's job-search history intact across an upgrade.
func migrate(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("reading schema version: %w", err)
	}

	existing, err := jobColumns(ctx, db)
	if err != nil {
		return err
	}

	for _, col := range addedJobColumns {
		if existing[col.name] {
			continue
		}
		// The name and definition come from the constant above, never from a
		// caller or a config value; SQLite does not accept them as bound
		// parameters, so this is a literal by necessity and not by choice.
		if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE jobs ADD COLUMN %s %s", col.name, col.definition)); err != nil {
			return fmt.Errorf("adding column jobs.%s: %w", col.name, err)
		}
	}

	existingHealth, err := sourceHealthColumns(ctx, db)
	if err != nil {
		return err
	}
	for _, col := range addedSourceHealthColumns {
		if existingHealth[col.name] {
			continue
		}
		if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE source_health ADD COLUMN %s %s", col.name, col.definition)); err != nil {
			return fmt.Errorf("adding column source_health.%s: %w", col.name, err)
		}
	}

	// A row announced before notified_score existed takes the new column's
	// zero default, which would make it look like it was announced at 0.00 and
	// turn its next re-evaluation into a bogus promotion. The score it was
	// announced at is the stored ai_score for those rows: before v0.6 the
	// score was only refreshed on a save after notification by re-evaluating
	// under a new configuration, so ai_score is the best record available.
	if _, err := db.ExecContext(ctx, `
		UPDATE jobs
		SET notified_score = ai_score
		WHERE notified_at IS NOT NULL AND notified_at != '' AND notified_score = 0
	`); err != nil {
		return fmt.Errorf("backfilling notified_score: %w", err)
	}

	// Version 2 removed minAIScore from the fingerprint, so a stamp written
	// under the old scheme cannot be compared with a new one. Clear the
	// stamps and the recorded dimensions once; the runner adopts rows with an
	// empty fingerprint as current on first contact, which avoids a false
	// backlog burst on upgrade (an edit made before upgrading is still
	// applied with -rescore, as documented for earlier migrations).
	if version < 2 {
		if _, err := db.ExecContext(ctx, `UPDATE jobs SET verdict_fingerprint = NULL WHERE verdict_fingerprint IS NOT NULL`); err != nil {
			return fmt.Errorf("clearing pre-v2 fingerprints: %w", err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM meta WHERE key = 'verdict_dimensions'`); err != nil {
			return fmt.Errorf("clearing pre-v2 recorded dimensions: %w", err)
		}
	}

	if _, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", currentUserVersion)); err != nil {
		return fmt.Errorf("recording schema version: %w", err)
	}
	return nil
}

// jobColumns returns the set of column names on the jobs table.
func jobColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('jobs')`)
	if err != nil {
		return nil, fmt.Errorf("reading the jobs table's columns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("reading the jobs table's columns: %w", err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the jobs table's columns: %w", err)
	}
	return cols, nil
}

// sourceHealthColumns returns the set of column names on the source_health
// table.
func sourceHealthColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('source_health')`)
	if err != nil {
		return nil, fmt.Errorf("reading the source_health table's columns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("reading the source_health table's columns: %w", err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the source_health table's columns: %w", err)
	}
	return cols, nil
}

// ensurePrivateFile creates the database file if needed and makes sure it is
// only readable by its owner. The database holds the operator's job-search
// history, so it has no reason to be group- or world-readable; the driver
// would otherwise create it 0644 & umask.
func ensurePrivateFile(path string) error {
	// The path comes from store.path in the operator's own config file,
	// not from any untrusted input.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: operator-configured path
	if err != nil {
		return fmt.Errorf("creating sqlite database file %q: %w", path, err)
	}

	// Chmod explicitly rather than relying on the creation mode above: the
	// mode is masked by umask, and an existing file keeps whatever mode it
	// was created with.
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("setting permissions on sqlite database file %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing sqlite database file %q: %w", path, err)
	}
	return nil
}

// Seen returns the verdict recorded for a job, or ok=false when it has never
// been recorded.
func (s *SQLiteStore) Seen(ctx context.Context, jobID string) (Verdict, bool, error) {
	var (
		v           Verdict
		firstSeenAt string
		reason      sql.NullString
		fingerprint sql.NullString
		notifiedAt  sql.NullString
		vetoed      sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT first_seen_at, ai_score, ai_reason, verdict_fingerprint, notified_at, notified_score, location_vetoed
		FROM jobs WHERE id = ?`, jobID).
		Scan(&firstSeenAt, &v.AIScore, &reason, &fingerprint, &notifiedAt, &v.NotifiedScore, &vetoed)
	if errors.Is(err, sql.ErrNoRows) {
		return Verdict{}, false, nil
	}
	if err != nil {
		return Verdict{}, false, fmt.Errorf("checking seen status for %q: %w", jobID, err)
	}

	v.FirstSeenAt, _ = time.Parse(time.RFC3339, firstSeenAt)
	v.AIReason = reason.String
	v.Fingerprint = fingerprint.String
	v.Notified = notifiedAt.Valid && notifiedAt.String != ""
	v.LocationVetoedKnown = vetoed.Valid
	v.LocationVetoed = vetoed.Valid && vetoed.Int64 != 0
	return v, true, nil
}

// Save records the outcome of processing rec.Job. If the job somehow
// already exists (e.g. a case that was re-evaluated), its AI score, reason
// and verdict fingerprint are refreshed but first_seen_at and notified_at
// are left untouched.
func (s *SQLiteStore) Save(ctx context.Context, rec Record) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO jobs (id, source, company, title, location, url, first_seen_at, ai_score, ai_reason, notified_at, verdict_fingerprint, location_vetoed)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			ai_score            = excluded.ai_score,
			ai_reason           = excluded.ai_reason,
			verdict_fingerprint = excluded.verdict_fingerprint,
			location_vetoed     = excluded.location_vetoed
	`,
		rec.Job.ID, rec.Job.Source, rec.Job.Company, rec.Job.Title, rec.Job.Location, rec.Job.URL,
		formatTime(rec.FirstSeenAt), rec.AIScore, rec.AIReason, formatTimePtr(rec.NotifiedAt), rec.Fingerprint, rec.LocationVetoed,
	)
	if err != nil {
		return fmt.Errorf("saving job %q: %w", rec.Job.ID, err)
	}
	return nil
}

// StampFingerprint records which configuration judged a stored verdict,
// changing nothing else about the row. It returns an error if no such job has
// been Saved yet.
func (s *SQLiteStore) StampFingerprint(ctx context.Context, jobID, fingerprint string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET verdict_fingerprint = ? WHERE id = ?`, fingerprint, jobID)
	if err != nil {
		return fmt.Errorf("stamping job %q: %w", jobID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rows affected for %q: %w", jobID, err)
	}
	if n == 0 {
		return fmt.Errorf("stamping job %q: no such job in store", jobID)
	}
	return nil
}

// MarkNotified stamps jobID as notified at the given time and at the given
// score. It returns an error if no such job has been Saved yet.
func (s *SQLiteStore) MarkNotified(ctx context.Context, jobID string, at time.Time, score float64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET notified_at = ?, notified_score = ? WHERE id = ?`,
		formatTime(at), score, jobID)
	if err != nil {
		return fmt.Errorf("marking job %q notified: %w", jobID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rows affected for %q: %w", jobID, err)
	}
	if n == 0 {
		return fmt.Errorf("marking job %q notified: no such job in store", jobID)
	}
	return nil
}

// Meta returns the value stored under key, or ok=false if it has never been
// written.
func (s *SQLiteStore) Meta(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading meta %q: %w", key, err)
	}
	return value, true, nil
}

// SetMeta stores value under key, replacing any previous value.
func (s *SQLiteStore) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	if err != nil {
		return fmt.Errorf("writing meta %q: %w", key, err)
	}
	return nil
}

// Get returns the persisted record for jobID, or ok=false if there isn't
// one. It's mainly used by tests and ad-hoc inspection.
func (s *SQLiteStore) Get(ctx context.Context, jobID string) (Record, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source, company, title, location, url, first_seen_at, ai_score, ai_reason, notified_at, verdict_fingerprint, location_vetoed
		FROM jobs WHERE id = ?`, jobID)

	var (
		rec         Record
		firstSeenAt string
		notifiedAt  sql.NullString
		vetoed      sql.NullInt64
	)
	err := row.Scan(
		&rec.Job.ID, &rec.Job.Source, &rec.Job.Company, &rec.Job.Title, &rec.Job.Location, &rec.Job.URL,
		&firstSeenAt, &rec.AIScore, &rec.AIReason, &notifiedAt, &rec.Fingerprint, &vetoed,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("getting job %q: %w", jobID, err)
	}

	rec.FirstSeenAt, _ = time.Parse(time.RFC3339, firstSeenAt)
	if notifiedAt.Valid && notifiedAt.String != "" {
		if t, err := time.Parse(time.RFC3339, notifiedAt.String); err == nil {
			rec.NotifiedAt = &t
		}
	}
	rec.LocationVetoed = vetoed.Valid && vetoed.Int64 != 0
	return rec, true, nil
}

// RecordSourceFetch records the result of one successful fetch of one source
// and returns the health afterwards.
//
// The read and the write share one transaction so two sources fetched
// concurrently cannot each read the same "previous streak" and both write
// the same next value. (The runner happens to fetch sources sequentially
// today, but the streak is stored state, and a lost update here would mean a
// dead board never crossing the alert threshold.)
func (s *SQLiteStore) RecordSourceFetch(ctx context.Context, source string, jobCount int, at time.Time) (SourceHealth, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SourceHealth{}, fmt.Errorf("recording fetch for %q: %w", source, err)
	}
	defer func() { _ = tx.Rollback() }()

	// A source with no row yet is treated as a streak of zero, which makes
	// a first-ever fetch of an empty board count as run one rather than
	// silently consuming an extra run before the guard notices.
	prev := 0
	var prevNonEmpty sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT consecutive_zero_runs, last_non_empty_at FROM source_health WHERE source = ?`, source).
		Scan(&prev, &prevNonEmpty)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		prev = 0
		prevNonEmpty = sql.NullString{}
	case err != nil:
		return SourceHealth{}, fmt.Errorf("reading health for %q: %w", source, err)
	}

	next := prev
	if jobCount == 0 {
		next++
	} else {
		next = 0
	}

	// Only a non-empty fetch moves the "last seen postings" timestamp; an
	// empty one must leave it alone, since it is the anchor the warning
	// reports.
	nonEmptyAt := prevNonEmpty
	if jobCount > 0 {
		nonEmptyAt = sql.NullString{String: formatTime(at), Valid: true}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO source_health (source, consecutive_zero_runs, consecutive_failure_runs, last_job_count, last_fetch_at, last_non_empty_at, last_error)
		VALUES (?, ?, 0, ?, ?, ?, NULL)
		ON CONFLICT(source) DO UPDATE SET
			consecutive_zero_runs   = excluded.consecutive_zero_runs,
			consecutive_failure_runs = 0,
			last_job_count          = excluded.last_job_count,
			last_fetch_at           = excluded.last_fetch_at,
			last_non_empty_at       = excluded.last_non_empty_at,
			last_error              = NULL
	`, source, next, jobCount, formatTime(at), nonEmptyAt); err != nil {
		return SourceHealth{}, fmt.Errorf("recording fetch for %q: %w", source, err)
	}

	if err := tx.Commit(); err != nil {
		return SourceHealth{}, fmt.Errorf("recording fetch for %q: %w", source, err)
	}

	h := SourceHealth{
		Source:                 source,
		ConsecutiveZeroRuns:    next,
		PreviousZeroRuns:       prev,
		ConsecutiveFailureRuns: 0,
		LastJobCount:           jobCount,
		LastFetchAt:            at,
	}
	if nonEmptyAt.Valid {
		h.LastNonEmptyAt, _ = time.Parse(time.RFC3339, nonEmptyAt.String)
	}
	return h, nil
}

// RecordSourceFailure records one failed fetch of one source and returns the
// health afterwards. The failed fetch does not advance the zero-posting streak
// (a failure is not a successful empty response), but it advances its own
// consecutive-failure streak and stores the error for the warning body.
func (s *SQLiteStore) RecordSourceFailure(ctx context.Context, source, fetchErr string, at time.Time) (SourceHealth, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SourceHealth{}, fmt.Errorf("recording fetch failure for %q: %w", source, err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		zeroRuns     int
		prevFailures int
		lastJobCount int
		lastFetchAt  string
		nonEmptyAt   sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT consecutive_zero_runs, consecutive_failure_runs, last_job_count, last_fetch_at, last_non_empty_at
		FROM source_health WHERE source = ?`, source).
		Scan(&zeroRuns, &prevFailures, &lastJobCount, &lastFetchAt, &nonEmptyAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		zeroRuns = 0
		prevFailures = 0
		lastJobCount = 0
		lastFetchAt = ""
		nonEmptyAt = sql.NullString{}
	case err != nil:
		return SourceHealth{}, fmt.Errorf("reading health for %q: %w", source, err)
	}

	next := prevFailures + 1
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO source_health (source, consecutive_zero_runs, consecutive_failure_runs, last_job_count, last_fetch_at, last_non_empty_at, last_error)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source) DO UPDATE SET
			consecutive_failure_runs = excluded.consecutive_failure_runs,
			last_error               = excluded.last_error
	`, source, zeroRuns, next, lastJobCount, lastFetchAt, nonEmptyAt, fetchErr); err != nil {
		return SourceHealth{}, fmt.Errorf("recording fetch failure for %q: %w", source, err)
	}

	if err := tx.Commit(); err != nil {
		return SourceHealth{}, fmt.Errorf("recording fetch failure for %q: %w", source, err)
	}

	h := SourceHealth{
		Source:                 source,
		ConsecutiveZeroRuns:    zeroRuns,
		ConsecutiveFailureRuns: next,
		LastJobCount:           lastJobCount,
		LastError:              fetchErr,
	}
	if lastFetchAt != "" {
		h.LastFetchAt, _ = time.Parse(time.RFC3339, lastFetchAt)
	}
	if nonEmptyAt.Valid {
		h.LastNonEmptyAt, _ = time.Parse(time.RFC3339, nonEmptyAt.String)
	}
	return h, nil
}

// SourceHealth returns the recorded health for one source, or ok=false if it
// has never been fetched.
func (s *SQLiteStore) SourceHealth(ctx context.Context, source string) (SourceHealth, bool, error) {
	var (
		h           SourceHealth
		lastFetchAt string
		nonEmptyAt  sql.NullString
		lastError   sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT source, consecutive_zero_runs, consecutive_failure_runs, last_job_count, last_fetch_at, last_non_empty_at, last_error
		FROM source_health WHERE source = ?`, source).
		Scan(&h.Source, &h.ConsecutiveZeroRuns, &h.ConsecutiveFailureRuns, &h.LastJobCount, &lastFetchAt, &nonEmptyAt, &lastError)
	if err == sql.ErrNoRows {
		return SourceHealth{}, false, nil
	}
	if err != nil {
		return SourceHealth{}, false, fmt.Errorf("reading health for %q: %w", source, err)
	}
	h.LastFetchAt, _ = time.Parse(time.RFC3339, lastFetchAt)
	if nonEmptyAt.Valid {
		h.LastNonEmptyAt, _ = time.Parse(time.RFC3339, nonEmptyAt.String)
	}
	h.LastError = lastError.String
	return h, true, nil
}

// Close releases the underlying database handle.
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

var _ Store = (*SQLiteStore)(nil)
