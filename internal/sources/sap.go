package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Erik-Schuetze/go-get-a-job/internal/httpbody"
	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
)

const (
	sapDefaultBaseURL = "https://jobs.sap.com"
	// sapPageSize is the server's cap; asking for more still returns 50 while
	// echoing the requested size in metadata.
	sapPageSize = 50
	// sapMaxPages guards pagination against a malformed page count.
	sapMaxPages = 200
	// sapDetailWorkers bounds concurrent detail requests; the shared client
	// paces requests per host.
	sapDetailWorkers = 8
)

var (
	sapJobsArrayRE  = regexp.MustCompile(`"jobs"\s*:\s*\[`)
	sapTotalPagesRE = regexp.MustCompile(`"totalPages"\s*:\s*([0-9]+)`)
	sapJSONLDRE     = regexp.MustCompile(`(?is)<script[^>]*type=["']application/ld\+json["'][^>]*>(.*?)</script>`)
)

// SAP fetches postings from SAP's current careers board at jobs.sap.com.
//
// The listing is a server-rendered Next.js page whose flight data embeds a
// structured jobs array (30 pages of 50 at the time of writing, ~1,466
// postings), and each detail page exposes a schema.org JobPosting JSON-LD
// block with the full description. Requesting the listing with `RSC: 1`
// returns the smaller flight payload; the shared client's HTTP/1.1 transport
// and honest User-Agent are accepted by the site.
type SAP struct {
	DisplayName string

	BaseURL          string
	HTTPClient       *http.Client
	MaxResponseBytes int64
}

// NewSAP builds a SAP source for SAP's current jobs.sap.com listing.
func NewSAP(displayName string) *SAP {
	return &SAP{
		DisplayName:      displayName,
		BaseURL:          sapDefaultBaseURL,
		HTTPClient:       defaultHTTPClient(),
		MaxResponseBytes: httpbody.MaxAPIBytes,
	}
}

func (s *SAP) Name() string { return "sap" }

func (s *SAP) Label() string { return "sap/" + strings.TrimSpace(s.DisplayName) }

type sapListingJob struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	URL            string `json:"url"`
	Teams          string `json:"teams"`
	Locations      string `json:"locations"`
	DisplayDate    string `json:"displayDate"`
	WorkPattern    string `json:"workPattern"`
	EmploymentType string `json:"employmentType"`
}

// Fetch retrieves all currently listed SAP postings, then fetches each
// posting's detail page for its description.
func (s *SAP) Fetch(ctx context.Context) ([]model.Job, error) {
	first, totalPages, err := s.fetchListingPage(ctx, 1)
	if err != nil {
		return nil, err
	}
	if len(first) == 0 {
		return nil, nil
	}

	listed := append([]sapListingJob(nil), first...)
	lastPage := totalPages
	if lastPage <= 0 || lastPage > sapMaxPages {
		lastPage = sapMaxPages
	}
	for page := 2; page <= lastPage; page++ {
		items, _, err := s.fetchListingPage(ctx, page)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			break
		}
		listed = append(listed, items...)
		if totalPages <= 0 && len(items) < sapPageSize {
			break
		}
	}

	jobs := make([]model.Job, 0, len(listed))
	for _, item := range listed {
		if item.ID == "" || item.Title == "" {
			continue
		}
		postingPath := sanitizePathSuffix(item.URL)
		if postingPath == "" {
			continue
		}
		jobs = append(jobs, model.Job{
			ID:             "sap:" + item.ID,
			Source:         s.Name(),
			Company:        s.DisplayName,
			Title:          item.Title,
			Location:       item.Locations,
			URL:            strings.TrimRight(s.BaseURL, "/") + postingPath,
			Department:     item.Teams,
			WorkplaceType:  item.WorkPattern,
			EmploymentType: item.EmploymentType,
			PostedAt:       parseRFC3339Best(item.DisplayDate),
		})
	}

	return s.enrichDescriptions(ctx, dedupeByID(jobs))
}

func (s *SAP) listingURL(page int) string {
	return fmt.Sprintf("%s/en/jobs/?pageSize=%d&page=%d", strings.TrimRight(s.BaseURL, "/"), sapPageSize, page)
}

func (s *SAP) fetchListingPage(ctx context.Context, page int) ([]sapListingJob, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.listingURL(page), nil)
	if err != nil {
		return nil, 0, fmt.Errorf("sap: building listing request: %w", err)
	}
	req.Header.Set("RSC", "1")

	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("sap: listing request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("sap: listing request: unexpected status %d", resp.StatusCode)
	}
	body, err := httpbody.ReadAll(resp.Body, s.MaxResponseBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("sap: reading listing response: %w", err)
	}

	text := string(body)
	loc := sapJobsArrayRE.FindStringIndex(text)
	if loc == nil {
		return nil, 0, fmt.Errorf("sap: listing response contained no jobs array")
	}
	arrayStart := loc[1] - 1 // the '[' at the end of the match

	var jobs []sapListingJob
	dec := json.NewDecoder(strings.NewReader(text[arrayStart:]))
	if err := dec.Decode(&jobs); err != nil {
		return nil, 0, fmt.Errorf("sap: decoding jobs array: %w", err)
	}

	totalPages := 0
	if m := sapTotalPagesRE.FindStringSubmatch(text); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			totalPages = n
		}
	}
	return jobs, totalPages, nil
}

// enrichDescriptions fetches each posting's detail page and fills in its
// description from the schema.org JobPosting JSON-LD. A single failed detail
// page keeps the posting with an empty description and is logged; if every
// detail fetch fails, or any detail fetch is still rate limited after retries,
// the source returns an error instead of persisting incomplete postings so the
// next run can fetch the board cleanly.
func (s *SAP) enrichDescriptions(ctx context.Context, jobs []model.Job) ([]model.Job, error) {
	if len(jobs) == 0 {
		return jobs, nil
	}

	results := make([]model.Job, len(jobs))
	stats := &detailFetchStats{}
	forEachBounded(ctx, len(jobs), sapDetailWorkers, func(i int) {
		job := jobs[i]
		desc, err := s.fetchDetailDescription(ctx, job.URL)
		if err != nil {
			stats.record(err)
			results[i] = job
			return
		}
		job.Description = desc
		results[i] = job
	})

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n := stats.rateLimitedCount(); n > 0 {
		return nil, fmt.Errorf("sap: %d of %d detail fetches were rate limited; aborting source: %w", n, len(jobs), stats.firstRateLimitError())
	}
	if stats.failureCount() == len(jobs) {
		return nil, fmt.Errorf("sap: all %d detail fetches failed: %w", len(jobs), stats.firstError())
	}
	logPartialDetailFailures(s.Label(), stats, len(jobs))
	return results, nil
}

func (s *SAP) fetchDetailDescription(ctx context.Context, postingURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, postingURL, nil)
	if err != nil {
		return "", fmt.Errorf("sap: building detail request: %w", err)
	}

	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("sap: detail request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", newHTTPStatusError(resp.StatusCode, "sap: detail request: unexpected status %d", resp.StatusCode)
	}

	body, err := httpbody.ReadAll(resp.Body, s.MaxResponseBytes)
	if err != nil {
		return "", fmt.Errorf("sap: reading detail response: %w", err)
	}
	return extractSAPDescription(string(body))
}

// extractSAPDescription returns the stripped description from the JobPosting
// JSON-LD block on a SAP detail page.
func extractSAPDescription(page string) (string, error) {
	for _, m := range sapJSONLDRE.FindAllStringSubmatch(page, -1) {
		if len(m) != 2 {
			continue
		}
		var posting struct {
			Type        json.RawMessage `json:"@type"`
			Description string          `json:"description"`
		}
		if err := json.Unmarshal([]byte(m[1]), &posting); err != nil {
			continue
		}
		if !strings.Contains(string(posting.Type), "JobPosting") {
			continue
		}
		if desc := stripHTML(posting.Description); desc != "" {
			return desc, nil
		}
	}
	return "", fmt.Errorf("sap: detail response contained no JobPosting description")
}

func dedupeByID(jobs []model.Job) []model.Job {
	seen := make(map[string]struct{}, len(jobs))
	out := make([]model.Job, 0, len(jobs))

	for _, j := range jobs {
		if _, ok := seen[j.ID]; ok {
			continue
		}
		seen[j.ID] = struct{}{}
		out = append(out, j)
	}

	return out
}
