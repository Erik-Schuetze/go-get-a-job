package httpclient

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestRetry_SharedCooldownPausesConcurrentRequests(t *testing.T) {
	var (
		mu   sync.Mutex
		hits []time.Time
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, time.Now())
		n := len(hits)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tr := &Retry{Base: srv.Client().Transport, MaxAttempts: 3}
	c := &http.Client{Transport: tr}

	done := make(chan error, 1)
	go func() {
		resp, err := c.Get(srv.URL) //nolint:noctx // test server with no request context needed
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()

	// Wait until the first 429 has installed the shared cooldown.
	deadline := time.Now().Add(time.Second)
	for {
		tr.mu.Lock()
		var until time.Time
		for _, u := range tr.cooldowns {
			if u.After(until) {
				until = u
			}
		}
		tr.mu.Unlock()
		if !until.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the first 429 to set the cooldown")
		}
		time.Sleep(2 * time.Millisecond)
	}

	start := time.Now()
	resp, err := c.Get(srv.URL) //nolint:noctx // test server with no request context needed
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	_ = resp.Body.Close()
	if elapsed := time.Since(start); elapsed < 800*time.Millisecond {
		t.Errorf("second request returned after %v; want it to wait out the shared cooldown", elapsed)
	}
	if err := <-done; err != nil {
		t.Fatalf("first GET: %v", err)
	}

	mu.Lock()
	got := len(hits)
	mu.Unlock()
	if got != 3 {
		t.Errorf("server saw %d requests, want 3 (429, retry of denied request, second request)", got)
	}
}
