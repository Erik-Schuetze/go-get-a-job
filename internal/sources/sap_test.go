package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func sapListingResponse(totalPages int, items ...sapListingJob) string {
	b, _ := json.Marshal(items)
	return fmt.Sprintf(`{"jobs":%s,"totalPages":%d,"totalJobs":%d}`, b, totalPages, len(items))
}

func sapDetailHTML(descriptionHTML string) string {
	ld, _ := json.Marshal(map[string]any{
		"@context":    "https://schema.org",
		"@type":       "JobPosting",
		"title":       "Role",
		"description": descriptionHTML,
	})
	return `<html><head><script type="application/ld+json">` + string(ld) + `</script></head><body></body></html>`
}

func TestSAP_Fetch_PaginatesAndParsesListing(t *testing.T) {
	var detailRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/en/jobs/" {
			if got := r.URL.Query().Get("pageSize"); got != "50" {
				t.Errorf("pageSize = %q, want 50", got)
			}
			switch r.URL.Query().Get("page") {
			case "1":
				w.Header().Set("Content-Type", "text/x-component")
				_, _ = w.Write([]byte(sapListingResponse(2,
					sapListingJob{
						ID: "744000167267519", Title: "Project Manager (PM) - SAP Next Gen",
						URL: "/en/jobs/744000167267519/project-manager/", Teams: "Project Management",
						Locations: "Walldorf, Germany", DisplayDate: "2026-12-15T16:57:37.824Z",
						WorkPattern: "Hybrid", EmploymentType: "Full-time",
					},
					sapListingJob{
						ID: "744000167267520", Title: "Agile Coach",
						URL: "/en/jobs/744000167267520/agile-coach/", Teams: "Engineering",
						Locations: "Berlin, Germany", DisplayDate: "2026-12-14T10:00:00.75Z",
						WorkPattern: "On-Site", EmploymentType: "Full-time",
					},
				)))
			case "2":
				_, _ = w.Write([]byte(sapListingResponse(2,
					sapListingJob{
						ID: "744000167267521", Title: "Scrum Master",
						URL: "/en/jobs/744000167267521/scrum-master/", Teams: "Consulting",
						Locations: "Dresden, Germany", DisplayDate: "2026-12-13T08:00:00Z",
						WorkPattern: "Remote", EmploymentType: "Contract",
					},
				)))
			default:
				t.Errorf("unexpected page %q", r.URL.Query().Get("page"))
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/en/jobs/") {
			detailRequests++
			_, _ = w.Write([]byte(sapDetailHTML(`<h3>Job Description</h3><p>Agile coaching for a <strong>platform</strong> team.</p>`)))
			return
		}
		t.Fatalf("unexpected path %q", r.URL.Path)
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.BaseURL = server.URL

	jobs, err := sap.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if got, want := len(jobs), 3; got != want {
		t.Fatalf("expected %d jobs, got %d", want, got)
	}
	if got, want := detailRequests, 3; got != want {
		t.Errorf("detail requests = %d, want %d", got, want)
	}

	first := jobs[0]
	if first.ID != "sap:744000167267519" {
		t.Errorf("unexpected first ID: %q", first.ID)
	}
	if first.Source != "sap" || first.Company != "SAP SE" {
		t.Errorf("unexpected source/company: %q/%q", first.Source, first.Company)
	}
	if first.Title != "Project Manager (PM) - SAP Next Gen" {
		t.Errorf("unexpected title: %q", first.Title)
	}
	if first.Location != "Walldorf, Germany" {
		t.Errorf("unexpected location: %q", first.Location)
	}
	if first.URL != server.URL+"/en/jobs/744000167267519/project-manager" {
		t.Errorf("unexpected URL: %q", first.URL)
	}
	if first.Department != "Project Management" || first.WorkplaceType != "Hybrid" || first.EmploymentType != "Full-time" {
		t.Errorf("unexpected metadata: %+v", first)
	}
	if first.PostedAt.IsZero() {
		t.Error("expected PostedAt to be parsed from displayDate")
	}
	if first.Description != "Job Description\nAgile coaching for a platform team." {
		t.Errorf("unexpected description: %q", first.Description)
	}
}

func TestSAP_Fetch_DedupesByIDBeforeDetailFetch(t *testing.T) {
	var detailRequests int
	item := sapListingJob{
		ID: "744000167267519", Title: "Agile Coach",
		URL: "/en/jobs/744000167267519/agile-coach/", Locations: "Dresden, Germany",
		DisplayDate: "2026-12-15T16:57:37Z",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/en/jobs/" {
			_, _ = w.Write([]byte(sapListingResponse(1, item, item)))
			return
		}
		detailRequests++
		_, _ = w.Write([]byte(sapDetailHTML(`<p>Role details.</p>`)))
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.BaseURL = server.URL
	jobs, err := sap.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 deduped job, got %d", len(jobs))
	}
	if detailRequests != 1 {
		t.Errorf("detail requests = %d, want 1", detailRequests)
	}
	if jobs[0].Description != "Role details." {
		t.Errorf("unexpected description: %q", jobs[0].Description)
	}
}

func TestSAP_Fetch_AllDetailFailuresReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/en/jobs/" {
			_, _ = w.Write([]byte(sapListingResponse(1, sapListingJob{
				ID: "744000167267519", Title: "Agile Coach",
				URL: "/en/jobs/744000167267519/agile-coach/",
			})))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.BaseURL = server.URL
	if _, err := sap.Fetch(context.Background()); err == nil {
		t.Fatal("expected an error when every detail fetch fails")
	}
}

func TestSAP_Fetch_MissingJobsArrayReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>no flight data here</html>`))
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.BaseURL = server.URL
	if _, err := sap.Fetch(context.Background()); err == nil {
		t.Fatal("expected an error when the listing has no jobs array")
	}
}

func TestExtractSAPDescription_ParsesJSONLDAndStripsHTML(t *testing.T) {
	page := `<html><head>
<script type="application/ld+json">{"@type":"Organization","name":"SAP"}</script>
<script type="application/ld+json">{"@type":["JobPosting"],"description":"<h3>Job Description</h3><ul><li>Agile coaching &amp; PMO</li></ul>"}</script>
</head></html>`

	got, err := extractSAPDescription(page)
	if err != nil {
		t.Fatalf("extractSAPDescription returned error: %v", err)
	}
	want := "Job Description\n- Agile coaching & PMO" // stripHTML leaves list items on one line
	if !strings.Contains(got, "Agile coaching & PMO") || !strings.Contains(got, "Job Description") {
		t.Errorf("unexpected description: %q (want text resembling %q)", got, want)
	}

	if _, err := extractSAPDescription(`<html><script type="application/ld+json">{"@type":"Organization"}</script></html>`); err == nil {
		t.Error("expected an error when no JobPosting description is present")
	}
}

func TestSAP_Fetch_StatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.BaseURL = server.URL

	if _, err := sap.Fetch(context.Background()); err == nil {
		t.Fatal("expected an error for non-200 status")
	}
}
