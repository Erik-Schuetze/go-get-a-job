package runner

import (
	"context"
	"testing"
	"time"

	"github.com/Erik-Schuetze/go-get-a-job/internal/filter"
	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
	"github.com/Erik-Schuetze/go-get-a-job/internal/sources"
)

type blockingSource struct {
	name    string
	started chan struct{}
	release chan struct{}
	jobs    []model.Job
}

func (b *blockingSource) Name() string  { return b.name }
func (b *blockingSource) Label() string { return b.name }
func (b *blockingSource) Fetch(ctx context.Context) ([]model.Job, error) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.jobs, nil
}

func TestRunner_Run_ProcessesFastSourceWhileAnotherFetchIsBlocked(t *testing.T) {
	slow := &blockingSource{
		name:    "slow",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	fastJob := model.Job{ID: "job-fast", Title: "Platform Engineer", Company: "Acme"}
	fast := &fakeSource{name: "fast", label: "fast", jobs: []model.Job{fastJob}}

	scorer := newFakeScorer()
	scorer.scores[fastJob.ID] = filter.AIScore{Score: 0.95, Reason: "great fit"}
	notifier := newFakeNotifier()
	st := newFakeStore()
	r := &Runner{
		Sources:  []sources.Source{slow, fast},
		Filter:   baseFilterConfig(),
		Profile:  "platform engineer",
		Scorer:   scorer,
		Store:    st,
		Notifier: notifier,
	}

	done := make(chan Summary, 1)
	go func() { done <- r.Run(context.Background()) }()

	select {
	case <-slow.started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow source was never fetched")
	}

	// The fast source must be fully processed and notified while the slow
	// source is still blocked in Fetch.
	deadline := time.Now().Add(2 * time.Second)
	for {
		notifier.mu.Lock()
		notified := len(notifier.notified)
		notifier.mu.Unlock()
		if notified > 0 {
			break
		}
		if time.Now().After(deadline) {
			close(slow.release)
			t.Fatal("fast source stayed blocked behind the slow source")
		}
		time.Sleep(2 * time.Millisecond)
	}
	select {
	case s := <-done:
		close(slow.release)
		t.Fatalf("Run returned before the slow source was released: %+v", s)
	default:
	}

	close(slow.release)
	select {
	case summary := <-done:
		if summary.Matched != 1 {
			t.Errorf("Matched = %d, want 1", summary.Matched)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not finish after releasing the slow source")
	}
}
