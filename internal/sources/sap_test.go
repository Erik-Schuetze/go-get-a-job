package sources

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func legacyRow(href, title, location string) string {
	return fmt.Sprintf(`
<tr class="data-row">
  <td class="colTitle" headers="hdrTitle">
    <span class="jobTitle hidden-phone">
      <a href="%s" class="jobTitle-link">%s</a>
    </span>
    <div class="jobdetail-phone visible-phone">
      <span class="jobTitle visible-phone">
        <a class="jobTitle-link" href="%s">%s</a>
      </span>
      <span class="jobLocation visible-phone"><span class="jobLocation">%s</span></span>
    </div>
  </td>
  <td class="colLocation hidden-phone" headers="hdrLocation">
    <span class="jobLocation">%s</span>
  </td>
</tr>`, href, title, href, title, location, location)
}

func legacyPage(total int, from, to int, rows ...string) string {
	return fmt.Sprintf(`
<table>
  <tbody>%s</tbody>
</table>
<span class="paginationLabel" aria-label="Results %d – %d">Results <b>%d – %d</b> of <b>%d</b></span>`,
		strings.Join(rows, "\n"), from, to, from, to, total)
}

func TestSAP_Fetch_PaginatesLegacySearch(t *testing.T) {
	first := legacyPage(
		3,
		1,
		2,
		legacyRow("/job/Walldorf-Role-A/1455741733/", "Role A", "Walldorf, DE, 69190"),
		legacyRow("/job/Berlin-Role-B/1455741734/", "Role B", "Berlin, DE, 10115"),
	)
	second := legacyPage(
		3,
		3,
		3,
		legacyRow("/job/Paris-Role-C/1455741735/", "Role C", "Paris, FR, 75001"),
	)

	var seenStartRows []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		seenStartRows = append(seenStartRows, r.URL.Query().Get("startrow"))
		switch r.URL.Query().Get("startrow") {
		case "":
			_, _ = w.Write([]byte(first))
		case "2":
			_, _ = w.Write([]byte(second))
		default:
			_, _ = w.Write([]byte(legacyPage(3, 0, 0)))
		}
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.LegacyBaseURL = server.URL

	jobs, err := sap.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}

	if got, want := len(jobs), 3; got != want {
		t.Fatalf("expected %d jobs, got %d", want, got)
	}
	if got, want := strings.Join(seenStartRows, ","), ",2"; got != want {
		t.Fatalf("unexpected startrow requests: got %q want %q", got, want)
	}

	if jobs[0].ID != "sap:1455741733" {
		t.Errorf("unexpected first ID: %q", jobs[0].ID)
	}
	if jobs[0].Source != "sap" || jobs[0].Company != "SAP SE" {
		t.Errorf("unexpected source/company: %q/%q", jobs[0].Source, jobs[0].Company)
	}
	if jobs[0].URL != server.URL+"/job/Walldorf-Role-A/1455741733" {
		t.Errorf("unexpected URL: %q", jobs[0].URL)
	}
}

func TestSAP_Fetch_DedupesDesktopAndMobileLinks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(legacyPage(
			1, 1, 1,
			legacyRow("/job/Paris-Role-C/1455741735/", "Role &amp; C", "Paris, FR, 75001"),
		)))
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.LegacyBaseURL = server.URL

	jobs, err := sap.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch returned error: %v", err)
	}
	if got, want := len(jobs), 1; got != want {
		t.Fatalf("expected %d job, got %d", want, got)
	}
	if jobs[0].Title != "Role & C" {
		t.Errorf("expected HTML-unescaped title, got %q", jobs[0].Title)
	}
}

func TestSAP_Fetch_StatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	sap := NewSAP("SAP SE")
	sap.LegacyBaseURL = server.URL

	if _, err := sap.Fetch(context.Background()); err == nil {
		t.Fatal("expected an error for non-200 status")
	}
}
