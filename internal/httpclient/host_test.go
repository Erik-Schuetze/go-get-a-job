package httpclient

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTransport_PacesPerHost(t *testing.T) {
	const interval = 200 * time.Millisecond
	srvA := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srvB.Close()

	tr := &Transport{Base: srvA.Client().Transport, MinInterval: interval}
	c := &http.Client{Transport: tr}

	resp, err := c.Get(srvA.URL) //nolint:noctx // test server with no request context needed
	if err != nil {
		t.Fatalf("GET A: %v", err)
	}
	_ = resp.Body.Close()

	// Host B has its own pacing bucket, so it must not wait for host A's
	// interval.
	start := time.Now()
	resp, err = c.Get(srvB.URL) //nolint:noctx // test server with no request context needed
	if err != nil {
		t.Fatalf("GET B: %v", err)
	}
	_ = resp.Body.Close()
	if elapsed := time.Since(start); elapsed >= interval/2 {
		t.Errorf("first request to host B waited %v; per-host pacing should not block on host A", elapsed)
	}

	// A second request to B does wait for B's own interval.
	start = time.Now()
	resp, err = c.Get(srvB.URL) //nolint:noctx // test server with no request context needed
	if err != nil {
		t.Fatalf("second GET B: %v", err)
	}
	_ = resp.Body.Close()
	if elapsed := time.Since(start); elapsed < interval/2 {
		t.Errorf("second request to host B took %v; expected its own pacing interval %v", elapsed, interval)
	}
}

func TestRetry_CooldownIsPerHost(t *testing.T) {
	var aCalls int
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aCalls++
		if aCalls == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	tr := &Retry{Base: srvA.Client().Transport, MaxAttempts: 3}
	c := &http.Client{Transport: tr}
	aHost := strings.ToLower(strings.TrimPrefix(srvA.URL, "http://"))

	done := make(chan error, 1)
	go func() {
		resp, err := c.Get(srvA.URL) //nolint:noctx // test server with no request context needed
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()

	deadline := time.Now().Add(time.Second)
	for {
		tr.mu.Lock()
		until := tr.cooldowns[aHost]
		tr.mu.Unlock()
		if !until.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for host A cooldown")
		}
		time.Sleep(2 * time.Millisecond)
	}

	start := time.Now()
	resp, err := c.Get(srvB.URL) //nolint:noctx // test server with no request context needed
	if err != nil {
		t.Fatalf("GET B: %v", err)
	}
	_ = resp.Body.Close()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("request to host B waited %v; host A's cooldown must not pause it", elapsed)
	}
	if err := <-done; err != nil {
		t.Fatalf("GET A: %v", err)
	}
}
