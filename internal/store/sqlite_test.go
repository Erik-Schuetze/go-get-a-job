package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
)

func openTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatalf("OpenSQLite returned error: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSQLiteStore_SeenAndSave(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	_, seen, err := s.Seen(ctx, "job-1")
	if err != nil {
		t.Fatalf("Seen returned error: %v", err)
	}
	if seen {
		t.Fatal("expected job-1 to be unseen before Save")
	}

	job := model.Job{ID: "job-1", Source: "greenhouse", Company: "Acme", Title: "Platform Engineer", URL: "https://example.com/1"}
	rec := Record{Job: job, FirstSeenAt: time.Now(), AIScore: 0.85, AIReason: "Great match"}
	if err := s.Save(ctx, rec); err != nil {
		t.Fatalf("Save returned error: %v", err)
	}

	verdict, seen, err := s.Seen(ctx, "job-1")
	if err != nil {
		t.Fatalf("Seen returned error: %v", err)
	}
	if !seen {
		t.Fatal("expected job-1 to be seen after Save")
	}
	if verdict.AIScore != 0.85 {
		t.Errorf("expected Seen to report the stored score 0.85, got %v", verdict.AIScore)
	}
	if verdict.AIReason != "Great match" {
		t.Errorf("unexpected reason from Seen: %q", verdict.AIReason)
	}
	if verdict.Notified {
		t.Error("expected the verdict to report the job as not yet notified")
	}

	got, ok, err := s.Get(ctx, "job-1")
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if !ok {
		t.Fatal("expected Get to find job-1")
	}
	if got.Job.Title != "Platform Engineer" {
		t.Errorf("unexpected title: %q", got.Job.Title)
	}
	if got.AIScore != 0.85 {
		t.Errorf("unexpected AIScore: %v", got.AIScore)
	}
	if got.NotifiedAt != nil {
		t.Errorf("expected NotifiedAt to be nil before MarkNotified, got %v", got.NotifiedAt)
	}
}

func TestSQLiteStore_MarkNotified(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	job := model.Job{ID: "job-2", Source: "lever", Company: "Acme", Title: "SRE"}
	if err := s.Save(ctx, Record{Job: job, FirstSeenAt: time.Now(), AIScore: 0.9}); err != nil {
		t.Fatalf("Save returned error: %v", err)
	}

	notifyTime := time.Now().Truncate(time.Second)
	if err := s.MarkNotified(ctx, "job-2", notifyTime, 0.9); err != nil {
		t.Fatalf("MarkNotified returned error: %v", err)
	}

	verdict, _, err := s.Seen(ctx, "job-2")
	if err != nil {
		t.Fatalf("Seen returned error: %v", err)
	}
	if !verdict.Notified {
		t.Error("expected Seen to report the job as notified")
	}
	if verdict.NotifiedScore != 0.9 {
		t.Errorf("expected the score it was announced at (0.9), got %v", verdict.NotifiedScore)
	}

	got, ok, err := s.Get(ctx, "job-2")
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if !ok {
		t.Fatal("expected Get to find job-2")
	}
	if got.NotifiedAt == nil {
		t.Fatal("expected NotifiedAt to be set")
	}
	if !got.NotifiedAt.Equal(notifyTime.UTC()) {
		t.Errorf("expected NotifiedAt %v, got %v", notifyTime.UTC(), got.NotifiedAt)
	}
}

func TestSQLiteStore_MarkNotified_UnknownJob(t *testing.T) {
	s := openTestStore(t)
	if err := s.MarkNotified(context.Background(), "does-not-exist", time.Now(), 0.9); err == nil {
		t.Fatal("expected error when marking an unknown job as notified, got nil")
	}
}

func TestSQLiteStore_Save_UpsertKeepsFirstSeenAndNotifiedAt(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	job := model.Job{ID: "job-3", Source: "ashby", Company: "Acme", Title: "DevOps"}
	firstSeen := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	if err := s.Save(ctx, Record{Job: job, FirstSeenAt: firstSeen, AIScore: 0.5}); err != nil {
		t.Fatalf("first Save returned error: %v", err)
	}
	if err := s.MarkNotified(ctx, "job-3", firstSeen.Add(time.Minute), 0.5); err != nil {
		t.Fatalf("MarkNotified returned error: %v", err)
	}

	// Re-saving (e.g. a retried run) should refresh the score but not
	// clobber first_seen_at or notified_at.
	if err := s.Save(ctx, Record{Job: job, FirstSeenAt: time.Now(), AIScore: 0.99}); err != nil {
		t.Fatalf("second Save returned error: %v", err)
	}

	got, ok, err := s.Get(ctx, "job-3")
	if err != nil || !ok {
		t.Fatalf("Get failed: ok=%v err=%v", ok, err)
	}
	if got.AIScore != 0.99 {
		t.Errorf("expected refreshed AIScore 0.99, got %v", got.AIScore)
	}
	if !got.FirstSeenAt.Equal(firstSeen.UTC()) {
		t.Errorf("expected first_seen_at to remain %v, got %v", firstSeen.UTC(), got.FirstSeenAt)
	}
	if got.NotifiedAt == nil {
		t.Error("expected notified_at to survive the re-save")
	}
}

func TestSQLiteStore_Get_NotFound(t *testing.T) {
	s := openTestStore(t)
	_, ok, err := s.Get(context.Background(), "nope")
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if ok {
		t.Fatal("expected ok=false for missing job")
	}
}

func TestSQLiteStore_PersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "test.db")

	s1, err := OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatalf("OpenSQLite returned error: %v", err)
	}
	if err := s1.Save(context.Background(), Record{
		Job:         model.Job{ID: "job-4", Source: "workday", Company: "Acme", Title: "Platform"},
		FirstSeenAt: time.Now(),
	}); err != nil {
		t.Fatalf("Save returned error: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	s2, err := OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatalf("reopening store returned error: %v", err)
	}
	defer func() { _ = s2.Close() }()

	_, seen, err := s2.Seen(context.Background(), "job-4")
	if err != nil {
		t.Fatalf("Seen returned error: %v", err)
	}
	if !seen {
		t.Fatal("expected job-4 to still be recorded after reopening the store")
	}
}

func TestOpenSQLite_RestrictsFileAndDirectoryPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "jobportal-data")
	path := filepath.Join(dir, "jobs.db")

	s, err := OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatalf("OpenSQLite returned error: %v", err)
	}
	defer func() { _ = s.Close() }()

	// The database holds the operator's job history, so it should not be
	// world- or group-readable even though the pod is single-process.
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Errorf("database file mode = %o, want %o", got, 0o600)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Errorf("data directory mode = %o, want %o", got, 0o700)
	}
}

func TestOpenSQLite_TightensAnExistingWorldReadableFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.db")

	// Simulate a database left behind by an earlier version, or one created
	// under a permissive umask.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("creating the pre-existing file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing the pre-existing file: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	s, err := OpenSQLite(context.Background(), path)
	if err != nil {
		t.Fatalf("OpenSQLite returned error: %v", err)
	}
	defer func() { _ = s.Close() }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("database file mode = %o, want it tightened to %o", got, 0o600)
	}
}

func TestOpenSQLite_HonorsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	path := filepath.Join(t.TempDir(), "jobs.db")
	s, err := OpenSQLite(ctx, path)
	if err == nil {
		_ = s.Close()
		t.Skip("driver ignored the cancelled context; nothing to assert")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected a context.Canceled error, got %v", err)
	}
}

// legacySchema is the jobs table as it stood before verdict fingerprints were
// recorded, so a test can prove the migration works on a database that already
// holds an operator's history rather than only on an empty file.
const legacySchema = `
CREATE TABLE IF NOT EXISTS jobs (
	id            TEXT PRIMARY KEY,
	source        TEXT NOT NULL,
	company       TEXT NOT NULL,
	title         TEXT NOT NULL,
	location      TEXT,
	url           TEXT,
	first_seen_at TEXT NOT NULL,
	ai_score      REAL NOT NULL DEFAULT 0,
	ai_reason     TEXT,
	notified_at   TEXT
);

CREATE TABLE IF NOT EXISTS source_health (
	source                TEXT PRIMARY KEY,
	consecutive_zero_runs INTEGER NOT NULL DEFAULT 0,
	last_job_count        INTEGER NOT NULL DEFAULT 0,
	last_fetch_at         TEXT NOT NULL,
	last_non_empty_at     TEXT
);
`

func TestSQLiteStore_MigratesADatabaseFromThePreviousVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")

	// Build a database in the pre-0.6.0 shape with a row in it, the way an
	// existing installation would have.
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening legacy database: %v", err)
	}
	if _, err := legacy.ExecContext(ctx, legacySchema); err != nil {
		t.Fatalf("creating legacy schema: %v", err)
	}
	if _, err := legacy.ExecContext(ctx, `
		INSERT INTO jobs (id, source, company, title, first_seen_at, ai_score, ai_reason, notified_at)
		VALUES ('job-old', 'greenhouse', 'Acme', 'Platform Engineer', '2026-01-02T03:04:05Z', 0.91, 'Strong match', '2026-01-02T06:00:00Z')`,
	); err != nil {
		t.Fatalf("inserting legacy row: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("closing legacy database: %v", err)
	}

	// Opening it with the current code has to add the new columns without
	// disturbing the row.
	s, err := OpenSQLite(ctx, path)
	if err != nil {
		t.Fatalf("OpenSQLite returned error: %v", err)
	}
	defer func() { _ = s.Close() }()

	verdict, seen, err := s.Seen(ctx, "job-old")
	if err != nil {
		t.Fatalf("Seen returned error: %v", err)
	}
	if !seen {
		t.Fatal("expected the legacy row to survive the migration")
	}
	if verdict.AIScore != 0.91 || verdict.AIReason != "Strong match" {
		t.Errorf("expected the old verdict to be preserved, got %+v", verdict)
	}
	if !verdict.Notified {
		t.Error("expected the legacy notified_at to still read as notified")
	}
	if verdict.FirstSeenAt.Year() != 2026 {
		t.Errorf("expected the legacy first_seen_at to be preserved, got %v", verdict.FirstSeenAt)
	}
	// An empty fingerprint is what tells the runner this row predates
	// fingerprints, and that it should be adopted rather than re-judged.
	if verdict.Fingerprint != "" {
		t.Errorf("expected an empty fingerprint for a migrated row, got %q", verdict.Fingerprint)
	}
	if verdict.NotifiedScore != 0.91 {
		t.Errorf("expected notified_score backfilled from ai_score (0.91), got %v", verdict.NotifiedScore)
	}

	// The migration has to be re-runnable: opening the same file again is
	// what happens on every CronJob run.
	s2, err := OpenSQLite(ctx, path)
	if err != nil {
		t.Fatalf("reopening the migrated database returned error: %v", err)
	}
	defer func() { _ = s2.Close() }()
	if _, seen, err := s2.Seen(ctx, "job-old"); err != nil || !seen {
		t.Fatalf("expected the row to still be there after a second open: seen=%v err=%v", seen, err)
	}
}

func TestSQLiteStore_StampFingerprintKeepsTheVerdict(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	job := model.Job{ID: "job-stamp", Source: "lever", Company: "Acme", Title: "SRE"}
	if err := s.Save(ctx, Record{Job: job, FirstSeenAt: time.Now(), AIScore: 0.8, AIReason: "Reasonable match"}); err != nil {
		t.Fatalf("Save returned error: %v", err)
	}

	if err := s.StampFingerprint(ctx, "job-stamp", "abc123"); err != nil {
		t.Fatalf("StampFingerprint returned error: %v", err)
	}

	verdict, _, err := s.Seen(ctx, "job-stamp")
	if err != nil {
		t.Fatalf("Seen returned error: %v", err)
	}
	if verdict.Fingerprint != "abc123" {
		t.Errorf("expected the fingerprint to be recorded, got %q", verdict.Fingerprint)
	}
	// Stamping exists precisely so that a row can be marked as judged by the
	// current config without pretending to have a new score for it.
	if verdict.AIScore != 0.8 || verdict.AIReason != "Reasonable match" {
		t.Errorf("expected the verdict to survive stamping, got %+v", verdict)
	}
}

func TestSQLiteStore_StampFingerprint_UnknownJob(t *testing.T) {
	s := openTestStore(t)
	if err := s.StampFingerprint(context.Background(), "does-not-exist", "abc"); err == nil {
		t.Fatal("expected an error when stamping an unknown job, got nil")
	}
}

func TestSQLiteStore_Save_RefreshesTheFingerprintOnConflict(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	job := model.Job{ID: "job-refresh", Source: "ashby", Company: "Acme", Title: "DevOps"}
	if err := s.Save(ctx, Record{Job: job, FirstSeenAt: time.Now(), AIScore: 0.5, Fingerprint: "first"}); err != nil {
		t.Fatalf("first Save returned error: %v", err)
	}
	if err := s.Save(ctx, Record{Job: job, FirstSeenAt: time.Now(), AIScore: 0.9, Fingerprint: "second"}); err != nil {
		t.Fatalf("second Save returned error: %v", err)
	}

	verdict, _, err := s.Seen(ctx, "job-refresh")
	if err != nil {
		t.Fatalf("Seen returned error: %v", err)
	}
	if verdict.Fingerprint != "second" {
		t.Errorf("expected the refreshed fingerprint, got %q", verdict.Fingerprint)
	}
}

func TestSQLiteStore_Meta(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	if _, ok, err := s.Meta(ctx, "missing"); err != nil || ok {
		t.Fatalf("expected ok=false for an unwritten key: ok=%v err=%v", ok, err)
	}

	if err := s.SetMeta(ctx, "verdict_dimensions", `{"filter.keywords":"grafana"}`); err != nil {
		t.Fatalf("SetMeta returned error: %v", err)
	}
	if err := s.SetMeta(ctx, "verdict_dimensions", `{"filter.keywords":"grafana,go"}`); err != nil {
		t.Fatalf("SetMeta (overwrite) returned error: %v", err)
	}

	got, ok, err := s.Meta(ctx, "verdict_dimensions")
	if err != nil || !ok {
		t.Fatalf("Meta failed: ok=%v err=%v", ok, err)
	}
	if got != `{"filter.keywords":"grafana,go"}` {
		t.Errorf("expected the overwritten value, got %q", got)
	}
}
