package sources

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Erik-Schuetze/go-get-a-job/internal/httpbody"
	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
)

const (
	sapLegacyDefaultBaseURL = "https://careers.sap.com"
	// sapLegacyMaxPages is a safety cap against runaway pagination if the page
	// shape changes and total-count parsing goes wrong.
	sapLegacyMaxPages = 200
)

var (
	sapLegacyRowRE                  = regexp.MustCompile(`(?s)<tr class="data-row">(.*?)</tr>`)
	sapLegacyLinkHrefFirstRE        = regexp.MustCompile(`(?s)<a[^>]*href="([^"]+)"[^>]*class="jobTitle-link"[^>]*>(.*?)</a>`)
	sapLegacyLinkClassFirstRE       = regexp.MustCompile(`(?s)<a[^>]*class="jobTitle-link"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	sapLegacyLocationRE             = regexp.MustCompile(`(?s)<td class="colLocation hidden-phone"[^>]*>.*?<span class="jobLocation">\s*(.*?)\s*</span>`)
	sapLegacyTotalResultsRE         = regexp.MustCompile(`(?is)Results.*?of\s*<b>\s*([0-9]+)\s*</b>`)
	sapLegacyPostingIDFromPathEndRE = regexp.MustCompile(`/([0-9]{6,})/?(?:\?|$)`)
)

// SAP fetches postings from SAP's public careers listing.
//
// The new jobs.sap.com board currently presents anti-bot challenges to simple
// HTTP clients, so this connector uses the still-public listings on
// careers.sap.com while SAP's migration is in progress.
type SAP struct {
	DisplayName string

	LegacyBaseURL    string
	HTTPClient       *http.Client
	MaxResponseBytes int64
}

// NewSAP builds a SAP source using SAP's public legacy careers listing.
func NewSAP(displayName string) *SAP {
	return &SAP{
		DisplayName:      displayName,
		LegacyBaseURL:    sapLegacyDefaultBaseURL,
		HTTPClient:       defaultHTTPClient(),
		MaxResponseBytes: httpbody.MaxAPIBytes,
	}
}

func (s *SAP) Name() string { return "sap" }

func (s *SAP) Label() string { return "sap/" + strings.TrimSpace(s.DisplayName) }

// Fetch retrieves all currently listed SAP postings from the paginated search
// results page.
func (s *SAP) Fetch(ctx context.Context) ([]model.Job, error) {
	firstPage, total, err := s.fetchLegacyPage(ctx, 0)
	if err != nil {
		return nil, err
	}

	if len(firstPage) == 0 {
		return nil, nil
	}

	pageSize := len(firstPage)
	if total < pageSize {
		total = pageSize
	}

	jobs := make([]model.Job, 0, total)
	jobs = append(jobs, firstPage...)

	if total <= pageSize {
		return jobs, nil
	}

	pages := (total + pageSize - 1) / pageSize
	if pages > sapLegacyMaxPages {
		pages = sapLegacyMaxPages
	}

	for page := 1; page < pages; page++ {
		startRow := page * pageSize
		pageJobs, _, err := s.fetchLegacyPage(ctx, startRow)
		if err != nil {
			return nil, err
		}
		if len(pageJobs) == 0 {
			break
		}
		jobs = append(jobs, pageJobs...)
	}

	return dedupeByID(jobs), nil
}

func (s *SAP) fetchLegacyPage(ctx context.Context, startRow int) ([]model.Job, int, error) {
	url, err := s.legacySearchURL(startRow)
	if err != nil {
		return nil, 0, fmt.Errorf("sap: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("sap: building request: %w", err)
	}

	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("sap: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("sap: unexpected status %d", resp.StatusCode)
	}

	body, err := httpbody.ReadAll(resp.Body, s.MaxResponseBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("sap: reading response: %w", err)
	}

	jobs := s.parseLegacyJobs(string(body))
	total := parseLegacyResultsTotal(string(body))
	if total <= 0 {
		total = len(jobs)
	}

	return jobs, total, nil
}

func (s *SAP) legacySearchURL(startRow int) (string, error) {
	rawQuery := "q=&sortColumn=referencedate&sortDirection=desc"
	if startRow > 0 {
		rawQuery += "&startrow=" + strconv.Itoa(startRow)
	}
	return buildURL(s.LegacyBaseURL, rawQuery, "search")
}

func (s *SAP) parseLegacyJobs(page string) []model.Job {
	rows := sapLegacyRowRE.FindAllStringSubmatch(page, -1)
	jobs := make([]model.Job, 0, len(rows))

	for _, row := range rows {
		fragment := row[1]

		href, title := parseLegacyJobLink(fragment)
		if href == "" || title == "" {
			continue
		}

		location := ""
		if m := sapLegacyLocationRE.FindStringSubmatch(fragment); len(m) == 2 {
			location = stripHTML(m[1])
		}

		postingURL := strings.TrimRight(s.LegacyBaseURL, "/") + sanitizePathSuffix(href)
		id := parseLegacyJobID(href)

		jobs = append(jobs, model.Job{
			ID:       "sap:" + id,
			Source:   s.Name(),
			Company:  s.DisplayName,
			Title:    title,
			Location: location,
			URL:      postingURL,
		})
	}

	return jobs
}

func parseLegacyResultsTotal(page string) int {
	m := sapLegacyTotalResultsRE.FindStringSubmatch(page)
	if len(m) != 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func parseLegacyJobLink(row string) (href string, title string) {
	if m := sapLegacyLinkHrefFirstRE.FindStringSubmatch(row); len(m) == 3 {
		return html.UnescapeString(strings.TrimSpace(m[1])), stripHTML(m[2])
	}
	if m := sapLegacyLinkClassFirstRE.FindStringSubmatch(row); len(m) == 3 {
		return html.UnescapeString(strings.TrimSpace(m[1])), stripHTML(m[2])
	}
	return "", ""
}

func parseLegacyJobID(href string) string {
	if m := sapLegacyPostingIDFromPathEndRE.FindStringSubmatch(href); len(m) == 2 {
		return m[1]
	}
	return strings.Trim(strings.TrimSpace(href), "/")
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
