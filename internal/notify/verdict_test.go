package notify

import (
	"context"
	"net/http"
	"testing"

	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
)

func TestNotify_RendersStructuredVerdictAsLabelledLines(t *testing.T) {
	server, captured := captureServer(t, http.StatusOK, "")
	n := NewNtfy(server.URL, "job-matches", "", nil)
	n.HTTPClient = server.Client()

	job := model.Job{
		Title:          "Project Manager",
		Company:        "SAP SE",
		Department:     "PMO",
		WorkplaceType:  "Hybrid",
		EmploymentType: "Full-time",
	}
	reason := "What: Project coordination for an SAP cloud team.\n" +
		"Why: Matches your PMO and Agile Coach work at SAP.\n" +
		"Gap: Requires hands-on S/4HANA consulting experience."

	if err := n.Notify(context.Background(), Match{
		Job:     job,
		Score:   0.62,
		Reason:  reason,
		Signals: []string{"PMO", "SAP"},
	}); err != nil {
		t.Fatalf("Notify returned error: %v", err)
	}

	want := "PMO · Hybrid · Full-time\nMatched: PMO, SAP\n\n" + reason
	if captured.body != want {
		t.Errorf("body =\n%q\nwant\n%q", captured.body, want)
	}
}
