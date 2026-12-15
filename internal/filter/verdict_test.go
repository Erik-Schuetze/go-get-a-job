package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/Erik-Schuetze/go-get-a-job/internal/model"
)

func TestAIScorer_Score_StructuredVerdict(t *testing.T) {
	var captured capturedRequest
	content := `{"score":0.62,"summary":"Project coordination for an SAP cloud team.","match":"Matches your PMO and Agile Coach work at SAP.","gap":"Requires hands-on S/4HANA consulting experience.","signals":["PMO","agile"],"locationOk":true}`
	server := fakeChatServer(t, content, &captured)
	defer server.Close()

	scorer := NewAIScorer(server.URL, "key", "deepseek-chat")
	score, err := scorer.Score(context.Background(), model.Job{Title: "Project Manager"}, "profile")
	if err != nil {
		t.Fatalf("Score returned error: %v", err)
	}

	want := "What: Project coordination for an SAP cloud team.\n" +
		"Why: Matches your PMO and Agile Coach work at SAP.\n" +
		"Gap: Requires hands-on S/4HANA consulting experience."
	if score.Reason != want {
		t.Errorf("Reason:\n%q\nwant:\n%q", score.Reason, want)
	}
	if score.Summary != "Project coordination for an SAP cloud team." {
		t.Errorf("Summary = %q", score.Summary)
	}
	if score.Match != "Matches your PMO and Agile Coach work at SAP." {
		t.Errorf("Match = %q", score.Match)
	}
	if score.Gap != "Requires hands-on S/4HANA consulting experience." {
		t.Errorf("Gap = %q", score.Gap)
	}
	for _, field := range []string{"summary", "match", "gap"} {
		if !strings.Contains(captured.body, field) {
			t.Errorf("expected request system prompt to ask for %q", field)
		}
	}
}

func TestAIScorer_Score_OmitsEmptyOrNoneGap(t *testing.T) {
	for _, gap := range []string{"", "None.", "N/A", "no notable gap", "   "} {
		t.Run(gap, func(t *testing.T) {
			content := `{"score":0.9,"summary":"A role.","match":"A reason.","gap":"` + strings.ReplaceAll(gap, `"`, `\"`) + `","signals":[]}`
			server := fakeChatServer(t, content, nil)
			defer server.Close()

			scorer := NewAIScorer(server.URL, "key", "deepseek-chat")
			score, err := scorer.Score(context.Background(), model.Job{Title: "x"}, "profile")
			if err != nil {
				t.Fatalf("Score returned error: %v", err)
			}
			if want := "What: A role.\nWhy: A reason."; score.Reason != want {
				t.Errorf("Reason = %q, want %q", score.Reason, want)
			}
		})
	}
}

func TestAIScorer_Score_StructuredFieldsAreSanitizedAndCapped(t *testing.T) {
	content := `{"score":0.9,"summary":"` + strings.Repeat("s", 500) + `\n\u001b]0;pwned","match":"` + strings.Repeat("m", 500) + `","gap":"` + strings.Repeat("g", 500) + `","signals":[]}`
	server := fakeChatServer(t, content, nil)
	defer server.Close()

	scorer := NewAIScorer(server.URL, "key", "deepseek-chat")
	score, err := scorer.Score(context.Background(), model.Job{Title: "x"}, "profile")
	if err != nil {
		t.Fatalf("Score returned error: %v", err)
	}

	if strings.ContainsAny(score.Reason, "\x1b\r") {
		t.Errorf("Reason still contains control characters: %q", score.Reason)
	}
	lines := strings.Split(score.Reason, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected What/Why/Gap lines, got %d: %q", len(lines), score.Reason)
	}
	for _, line := range lines {
		if fields := strings.SplitN(line, ": ", 2); len(fields) != 2 {
			t.Errorf("line is not labelled: %q", line)
		} else if len([]rune(fields[1])) > maxVerdictFieldChars+3 {
			t.Errorf("%s field was not capped: %d runes", fields[0], len([]rune(fields[1])))
		}
	}
	if got := len([]rune(score.Reason)); got > maxReasonChars+6 {
		t.Errorf("Reason is %d runes, want at most ~%d", got, maxReasonChars)
	}
}

func TestAIScorer_Score_LegacyReasonStillWorks(t *testing.T) {
	var captured capturedRequest
	server := fakeChatServer(t, `{"score":0.8,"reason":"Old prose verdict.","signals":[]}`, &captured)
	defer server.Close()

	scorer := NewAIScorer(server.URL, "key", "deepseek-chat")
	score, err := scorer.Score(context.Background(), model.Job{Title: "x"}, "profile")
	if err != nil {
		t.Fatalf("Score returned error: %v", err)
	}
	if score.Reason != "Old prose verdict." {
		t.Errorf("Reason = %q, want legacy fallback", score.Reason)
	}
}
