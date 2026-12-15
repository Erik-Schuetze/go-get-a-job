package sources

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/Erik-Schuetze/go-get-a-job/internal/httpbody"
	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
)

const (
	smartRecruitersDefaultBaseURL = "https://api.smartrecruiters.com/v1/companies"
	smartRecruitersPageSize       = 100
	// smartRecruitersMaxResults is a safety cap against runaway pagination
	// on unexpectedly huge boards; SmartRecruiters customers are typically
	// well under this.
	smartRecruitersMaxResults = 2000
	// smartRecruitersDetailWorkers bounds how many concurrent per-posting
	// detail requests we make (the list endpoint doesn't include the
	// public URL or description, so a second request per posting is
	// required - see fetchDetail).
	smartRecruitersDetailWorkers = 8
)

// SmartRecruiters fetches postings from a company's public SmartRecruiters
// job-board API. The list endpoint
// (GET https://api.smartrecruiters.com/v1/companies/{company}/postings)
// only returns title/location/id - the public posting URL and description
// are only available from the per-posting detail endpoint
// (GET .../postings/{id}), which this connector fetches for every listed
// posting using a small bounded worker pool. Both endpoints are free and
// unauthenticated.
type SmartRecruiters struct {
	Company     string
	DisplayName string

	BaseURL          string
	HTTPClient       *http.Client
	MaxResponseBytes int64
}

// NewSmartRecruiters builds a SmartRecruiters source for the given company
// identifier and human-readable display name.
func NewSmartRecruiters(company, displayName string) *SmartRecruiters {
	return &SmartRecruiters{
		Company:          company,
		DisplayName:      displayName,
		BaseURL:          smartRecruitersDefaultBaseURL,
		HTTPClient:       defaultHTTPClient(),
		MaxResponseBytes: httpbody.MaxJSONBytes,
	}
}

func (s *SmartRecruiters) Name() string { return "smartrecruiters" }

func (s *SmartRecruiters) Label() string { return "smartrecruiters/" + s.Company }

type smartRecruitersListResponse struct {
	TotalFound int                       `json:"totalFound"`
	Content    []smartRecruitersListItem `json:"content"`
}

type smartRecruitersListItem struct {
	ID           string                  `json:"id"`
	Name         string                  `json:"name"`
	ReleasedDate string                  `json:"releasedDate"`
	Location     smartRecruitersLocation `json:"location"`

	// Department and TypeOfEmployment are objects carrying a human-readable
	// label beside their id, and the label is what belongs on a
	// notification. Both are display only.
	Department       smartRecruitersLabel `json:"department"`
	TypeOfEmployment smartRecruitersLabel `json:"typeOfEmployment"`
}

type smartRecruitersLocation struct {
	FullLocation string `json:"fullLocation"`
}

// smartRecruitersLabel is the {id,label} shape SmartRecruiters uses for every
// classification field.
type smartRecruitersLabel struct {
	Label string `json:"label"`
}

type smartRecruitersDetail struct {
	PostingURL string               `json:"postingUrl"`
	JobAd      smartRecruitersJobAd `json:"jobAd"`
}

type smartRecruitersJobAd struct {
	Sections smartRecruitersSections `json:"sections"`
}

type smartRecruitersSections struct {
	JobDescription *smartRecruitersSection `json:"jobDescription"`
	Qualifications *smartRecruitersSection `json:"qualifications"`
}

type smartRecruitersSection struct {
	Text string `json:"text"`
}

// Fetch retrieves every open posting on this company's SmartRecruiters
// board, enriched with the description and public URL from each
// posting's detail endpoint. Individual detail-fetch failures are skipped and
// logged so one bad posting can't sink an entire run; if every detail fetch
// fails, or any is still rate limited after retries, the source returns an
// error so it does not save incomplete postings.
func (s *SmartRecruiters) Fetch(ctx context.Context) ([]model.Job, error) {
	items, err := s.fetchList(ctx)
	if err != nil {
		return nil, err
	}

	stats := &detailFetchStats{}
	results := make([]*model.Job, len(items))
	forEachBounded(ctx, len(items), smartRecruitersDetailWorkers, func(i int) {
		job, err := s.fetchDetail(ctx, items[i])
		if err != nil {
			stats.record(err)
			return
		}
		results[i] = job
	})

	jobs := make([]model.Job, 0, len(items))
	for _, j := range results {
		if j != nil {
			jobs = append(jobs, *j)
		}
	}
	if n := stats.rateLimitedCount(); n > 0 {
		return nil, fmt.Errorf("smartrecruiters(%s): %d of %d detail fetches were rate limited; aborting source: %w", s.Company, n, len(items), stats.firstRateLimitError())
	}
	if len(items) > 0 && len(jobs) == 0 && stats.failureCount() == len(items) {
		return nil, fmt.Errorf("smartrecruiters(%s): all %d detail fetches failed: %w", s.Company, len(items), stats.firstError())
	}
	logPartialDetailFailures(s.Label(), stats, len(items))
	return jobs, nil
}

func (s *SmartRecruiters) fetchList(ctx context.Context) ([]smartRecruitersListItem, error) {
	var all []smartRecruitersListItem
	offset := 0

	for {
		url, err := buildURL(s.BaseURL, fmt.Sprintf("limit=%d&offset=%d", smartRecruitersPageSize, offset), s.Company, "postings")
		if err != nil {
			return nil, fmt.Errorf("smartrecruiters(%s): %w", s.Company, err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("smartrecruiters(%s): building list request: %w", s.Company, err)
		}

		resp, err := s.HTTPClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("smartrecruiters(%s): list request failed: %w", s.Company, err)
		}

		var parsed smartRecruitersListResponse
		decErr := httpbody.DecodeJSON(resp.Body, s.MaxResponseBytes, &parsed)
		status := resp.StatusCode
		_ = resp.Body.Close()

		if status != http.StatusOK {
			return nil, fmt.Errorf("smartrecruiters(%s): unexpected status %d", s.Company, status)
		}
		if decErr != nil {
			return nil, fmt.Errorf("smartrecruiters(%s): reading list response: %w", s.Company, decErr)
		}

		all = append(all, parsed.Content...)
		offset += len(parsed.Content)

		if len(parsed.Content) == 0 || offset >= parsed.TotalFound || offset >= smartRecruitersMaxResults {
			break
		}
	}

	return all, nil
}

func (s *SmartRecruiters) fetchDetail(ctx context.Context, item smartRecruitersListItem) (*model.Job, error) {
	// item.ID comes back from the list response, so it is untrusted input
	// being placed in a path - encoded as a single segment so a value like
	// "1/../../admin" can't become extra path components.
	url, err := buildURL(s.BaseURL, "", s.Company, "postings", item.ID)
	if err != nil {
		return nil, fmt.Errorf("smartrecruiters(%s): %w", s.Company, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("smartrecruiters(%s): building detail request for %s: %w", s.Company, item.ID, err)
	}

	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("smartrecruiters(%s): detail request failed for %s: %w", s.Company, item.ID, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, newHTTPStatusError(resp.StatusCode, "smartrecruiters(%s): unexpected detail status %d for %s", s.Company, resp.StatusCode, item.ID)
	}

	var detail smartRecruitersDetail
	if err := httpbody.DecodeJSON(resp.Body, s.MaxResponseBytes, &detail); err != nil {
		return nil, fmt.Errorf("smartrecruiters(%s): reading detail for %s: %w", s.Company, item.ID, err)
	}

	var descParts []string
	if detail.JobAd.Sections.JobDescription != nil {
		descParts = append(descParts, stripHTML(detail.JobAd.Sections.JobDescription.Text))
	}
	if detail.JobAd.Sections.Qualifications != nil {
		descParts = append(descParts, stripHTML(detail.JobAd.Sections.Qualifications.Text))
	}

	return &model.Job{
		ID:          fmt.Sprintf("smartrecruiters:%s:%s", s.Company, item.ID),
		Source:      s.Name(),
		Company:     s.DisplayName,
		Title:       item.Name,
		Location:    item.Location.FullLocation,
		URL:         detail.PostingURL,
		Description: strings.Join(descParts, "\n\n"),
		PostedAt:    parseRFC3339Best(item.ReleasedDate),

		Department:     item.Department.Label,
		EmploymentType: item.TypeOfEmployment.Label,
	}, nil
}
