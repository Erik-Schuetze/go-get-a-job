package config

import (
	"reflect"
	"strings"
	"testing"
)

// baseFingerprintConfig is a config with every verdict dimension populated, so
// each test can change exactly one of them and see the fingerprint move.
func baseFingerprintConfig() Config {
	great := 0.85
	return Config{
		Sources: []SourceConfig{{Type: "greenhouse", Company: "acme"}},
		Filter: FilterConfig{
			Keywords:   []string{"platform", "devops"},
			Locations:  LocationConfig{Accept: []string{"Germany", "Remote"}, Unmatched: LocationUnmatchedReject},
			MinAIScore: 0.7,
		},
		AI: AIConfig{
			Profile:      "I am a Go developer.",
			Instructions: "Prefer platform work.",
			Model:        "gpt-5",
		},
		Notify: NotifyConfig{Ntfy: NtfyConfig{
			Topic:      "jobs",
			MatchTiers: []MatchTier{{MinScore: &great, Emoji: "⭐", Priority: 4}, {Emoji: "💼", Priority: 3}},
		}},
	}
}

func TestVerdictFingerprint_StableAcrossCosmeticEdits(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"keyword order", func(c *Config) { c.Filter.Keywords = []string{"devops", "platform"} }},
		{"keyword case", func(c *Config) { c.Filter.Keywords = []string{"Platform", "DEVOPS"} }},
		{"keyword padding", func(c *Config) { c.Filter.Keywords = []string{"  platform ", "devops\n"} }},
		{"duplicate keywords", func(c *Config) { c.Filter.Keywords = []string{"platform", "devops", "Platform"} }},
		{"reordered accept entries", func(c *Config) {
			c.Filter.Locations.Accept = []string{"Remote", "Germany"}
		}},
		{"punctuation and case in an accept entry", func(c *Config) {
			c.Filter.Locations.Accept = []string{"GERMANY", "(remote)"}
		}},
		{"profile padding", func(c *Config) { c.AI.Profile = "\n  I am a Go developer.  \n" }},
		{"empty unmatched is the same as reject", func(c *Config) { c.Filter.Locations.Unmatched = "" }},
		{"threshold change is applied to stored scores, not the AI fingerprint", func(c *Config) {
			c.Filter.MinAIScore = 0.4
		}},
		{"sources are not part of the verdict", func(c *Config) {
			c.Sources = append(c.Sources, SourceConfig{Type: "lever", Company: "other"})
		}},
		{"notification presentation is not part of the verdict", func(c *Config) {
			c.Notify.Ntfy.MatchTiers[0].Emoji = "🔥"
			c.Notify.Ntfy.MatchTiers[0].Priority = 5
			c.Notify.Ntfy.Topic = "other-topic"
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := baseFingerprintConfig()
			edited := baseFingerprintConfig()
			tt.mutate(&edited)

			if base.VerdictFingerprint() != edited.VerdictFingerprint() {
				t.Errorf("expected an unchanged fingerprint, got %s and %s",
					base.VerdictFingerprint(), edited.VerdictFingerprint())
			}
		})
	}
}

func TestVerdictFingerprint_ChangesForEveryVerdictDimension(t *testing.T) {
	tests := []struct {
		name   string
		dim    string
		mutate func(*Config)
	}{
		{"keyword added", DimensionKeywords, func(c *Config) {
			c.Filter.Keywords = append(c.Filter.Keywords, "grafana")
		}},
		{"keyword internal whitespace", DimensionKeywords, func(c *Config) {
			c.Filter.Keywords = []string{"platform  engineering", "devops"}
		}},
		{"location accept tightened", DimensionLocations, func(c *Config) {
			c.Filter.Locations.Accept = []string{"Berlin"}
		}},
		{"location unmatched mode", DimensionLocations, func(c *Config) {
			c.Filter.Locations.Unmatched = LocationUnmatchedPass
		}},
		{"profile edited", DimensionAIProfile, func(c *Config) { c.AI.Profile += " Grafana work counts extra." }},
		{"profile internal whitespace", DimensionAIProfile, func(c *Config) {
			c.AI.Profile = "I am a  Go developer."
		}},
		{"instructions edited", DimensionInstructions, func(c *Config) { c.AI.Instructions = "Anything." }},
		{"model swapped", DimensionAIModel, func(c *Config) { c.AI.Model = "gpt-5-mini" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := baseFingerprintConfig()
			edited := baseFingerprintConfig()
			tt.mutate(&edited)

			if base.VerdictFingerprint() == edited.VerdictFingerprint() {
				t.Fatal("expected the fingerprint to change")
			}

			changed := ChangedVerdictDimensions(base.VerdictDimensions(), edited.VerdictDimensions())
			if !reflect.DeepEqual(changed, []string{tt.dim}) {
				t.Errorf("expected only %q to be reported as changed, got %v", tt.dim, changed)
			}
		})
	}
}

func TestChangedVerdictDimensions_SortedAndEmptyWhenIdentical(t *testing.T) {
	base := baseFingerprintConfig()
	if changed := ChangedVerdictDimensions(base.VerdictDimensions(), base.VerdictDimensions()); len(changed) != 0 {
		t.Errorf("expected no changed dimensions, got %v", changed)
	}

	edited := baseFingerprintConfig()
	edited.Filter.Keywords = []string{"grafana"}
	edited.AI.Model = "gpt-5-mini"

	changed := ChangedVerdictDimensions(base.VerdictDimensions(), edited.VerdictDimensions())
	want := []string{DimensionAIModel, DimensionKeywords}
	if !reflect.DeepEqual(changed, want) {
		t.Errorf("expected %v, got %v", want, changed)
	}
}

// A dimension that exists on one side and not the other is still a change:
// reporting "nothing changed" while postings were re-judged would be worse
// than reporting a dimension the reader does not recognise.
func TestChangedVerdictDimensions_HandlesMissingKeys(t *testing.T) {
	before := map[string]string{DimensionKeywords: "platform"}
	after := map[string]string{"something.else": "x"}

	changed := ChangedVerdictDimensions(before, after)
	want := []string{DimensionKeywords, "something.else"}
	if !reflect.DeepEqual(changed, want) {
		t.Errorf("expected %v, got %v", want, changed)
	}
}

func TestFingerprintOf_IsShortAndDistinguishesOrdering(t *testing.T) {
	fp := FingerprintOf(map[string]string{DimensionKeywords: "platform"})
	if len(fp) != 16 {
		t.Errorf("expected a 16-character fingerprint, got %q", fp)
	}
	if strings.ContainsAny(fp, "\x00 \n") {
		t.Errorf("expected a fingerprint safe to log, got %q", fp)
	}

	// The NUL separators exist so that moving text across a dimension
	// boundary cannot hash the same.
	a := FingerprintOf(map[string]string{"a": "1", "b": "2"})
	b := FingerprintOf(map[string]string{"a": "1b", "b": "2"})
	if a == b {
		t.Error("expected different fingerprints when a boundary shifts")
	}
}

func TestVerdictFingerprint_MatchesFingerprintOfDimensions(t *testing.T) {
	cfg := baseFingerprintConfig()
	if got, want := cfg.VerdictFingerprint(), FingerprintOf(cfg.VerdictDimensions()); got != want {
		t.Errorf("VerdictFingerprint() = %s, FingerprintOf(VerdictDimensions()) = %s", got, want)
	}
}

func TestMatchTierIndexFor(t *testing.T) {
	tiers := DefaultMatchTiers() // 0.95, 0.85, catch-all

	tests := []struct {
		score float64
		want  int
	}{
		{1.0, 0},
		{0.95, 0},
		{0.94, 1},
		{0.85, 1},
		{0.84, 2},
		{0.0, 2},
	}

	for _, tt := range tests {
		if got := MatchTierIndexFor(tiers, tt.score); got != tt.want {
			t.Errorf("MatchTierIndexFor(%v) = %d, want %d", tt.score, got, tt.want)
		}
		// The method and the free function have to agree, since one decides
		// the emoji and the other decides whether a posting was promoted.
		if got := (NtfyConfig{MatchTiers: tiers}).MatchTierIndexFor(tt.score); got != tt.want {
			t.Errorf("NtfyConfig.MatchTierIndexFor(%v) = %d, want %d", tt.score, got, tt.want)
		}
		// And the emoji lookup has to land on the tier the promotion
		// comparison counts, or a notification could be labelled as one tier
		// and judged against another.
		if got := (NtfyConfig{MatchTiers: tiers}).MatchTierFor(tt.score); got != tiers[tt.want] {
			t.Errorf("MatchTierFor(%v) = %+v, want %+v", tt.score, got, tiers[tt.want])
		}
	}

	if got := MatchTierIndexFor(nil, 0.9); got != -1 {
		t.Errorf("expected -1 with no tiers configured, got %d", got)
	}
}

func TestMatchTierImproves(t *testing.T) {
	tiers := DefaultMatchTiers()

	tests := []struct {
		name          string
		newScore, old float64
		want          bool
	}{
		{"same tier", 0.96, 0.99, false},
		{"higher score, same tier", 0.86, 0.90, false},
		{"one tier up", 0.86, 0.72, true},
		{"two tiers up", 0.96, 0.72, true},
		{"one tier down", 0.72, 0.86, false},
		{"identical", 0.80, 0.80, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MatchTierImproves(tiers, tt.newScore, tt.old); got != tt.want {
				t.Errorf("MatchTierImproves(%v, %v) = %v, want %v", tt.newScore, tt.old, got, tt.want)
			}
		})
	}

	if MatchTierImproves(nil, 0.9, 0.5) {
		t.Error("expected no promotion when no tiers are configured")
	}
}
