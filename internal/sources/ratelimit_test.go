package sources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDetailFetchStats_ClassifiesRateLimits(t *testing.T) {
	stats := &detailFetchStats{}
	stats.record(newHTTPStatusError(http.StatusNotFound, "404"))
	stats.record(newHTTPStatusError(http.StatusTooManyRequests, "429"))
	stats.record(newHTTPStatusError(http.StatusServiceUnavailable, "503"))

	if got := stats.failureCount(); got != 3 {
		t.Errorf("failureCount = %d, want 3", got)
	}
	if got := stats.rateLimitedCount(); got != 2 {
		t.Errorf("rateLimitedCount = %d, want 2", got)
	}
	if !strings.Contains(stats.firstRateLimitError().Error(), "429") {
		t.Errorf("firstRateLimitError = %v, want the first rate-limit error", stats.firstRateLimitError())
	}
	if isRateLimitedError(errors.New("plain error")) {
		t.Error("plain error must not be classified as rate limited")
	}
}

func TestSAP_Fetch_RateLimitedDetailAbortsSource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/en/jobs/" {
			_, _ = w.Write([]byte(sapListingResponse(1,
				sapListingJob{
					ID: "job-ok", Title: "Project Manager",
					URL: "/en/jobs/job-ok/project-manager/", Locations: "Berlin, Germany",
				},
				sapListingJob{
					ID: "job-limited", Title: "Agile Coach",
					URL: "/en/jobs/job-limited/agile-coach/", Locations: "Dresden, Germany",
				},
			)))
			return
		}
		if strings.Contains(r.URL.Path, "job-limited") {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(sapDetailHTML(`<p>Role details.</p>`)))
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.BaseURL = server.URL

	jobs, err := sap.Fetch(context.Background())
	if err == nil {
		t.Fatal("expected a rate-limited detail fetch to abort the source")
	}
	if jobs != nil {
		t.Errorf("expected no partial jobs from an aborted source, got %d", len(jobs))
	}
	if !strings.Contains(err.Error(), "rate limited") {
		t.Errorf("error = %v, want it to say the detail fetch was rate limited", err)
	}
}
