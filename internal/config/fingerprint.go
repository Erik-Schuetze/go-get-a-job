package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// Names of the configuration dimensions that can change the AI verdict stored
// for a posting. They are stable strings because they are logged by name
// ("filter.keywords, ai.profile") to explain why a batch of notifications
// arrived.
const (
	DimensionKeywords     = "filter.keywords"
	DimensionLocations    = "filter.locations"
	DimensionAIProfile    = "ai.profile"
	DimensionInstructions = "ai.instructions"
	DimensionAIModel      = "ai.model"
)

// VerdictDimensions returns the parts of the configuration that decide what
// the AI score means, one canonical string per dimension.
//
// filter.minAIScore is deliberately absent: the threshold is applied to the
// stored score on every run, so changing it re-classifies stored verdicts
// without asking the model again. Including it here would re-score and re-bill
// the whole live board for a value that decides only whether a score notifies.
//
// The other exclusions are deliberate too: sources and guard only change what
// is fetched, store only where it is kept, and notify only how a match is
// presented. Including notify would re-score the whole board because the
// operator adjusted an emoji.
func (c Config) VerdictDimensions() map[string]string {
	return map[string]string{
		DimensionKeywords:     canonicalKeywords(c.Filter.Keywords),
		DimensionLocations:    canonicalLocations(c.Filter.Locations),
		DimensionAIProfile:    strings.TrimSpace(c.AI.Profile),
		DimensionInstructions: strings.TrimSpace(c.AI.Instructions),
		DimensionAIModel:      strings.TrimSpace(c.AI.Model),
	}
}

// VerdictFingerprint identifies the configuration that produced the verdicts
// already in the store, so a posting can be re-judged when that
// configuration changes and skipped when it has not.
//
// Sixteen hex characters is plenty: the value is only ever compared for
// equality and printed in logs, never used to make a decision on its own or
// to protect anything.
func (c Config) VerdictFingerprint() string {
	return FingerprintOf(c.VerdictDimensions())
}

// FingerprintOf identifies a dimension map (see VerdictDimensions).
//
// It takes the map rather than the config so that a caller holding only the
// dimensions - the runner, which has no business with the rest of the
// configuration - can derive the same value the config would, instead of being
// handed a fingerprint alongside the map and risking the two disagreeing.
func FingerprintOf(dims map[string]string) string {
	names := make([]string, 0, len(dims))
	for name := range dims {
		names = append(names, name)
	}
	sort.Strings(names)

	h := sha256.New()
	for _, name := range names {
		// NUL separators keep the serialization unambiguous: without them
		// two dimensions could shift text across their boundary and hash the
		// same. The write cannot fail - a hash.Hash never returns an error -
		// so there is nothing to do with it.
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", name, dims[name])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ChangedVerdictDimensions reports which dimensions differ between two
// VerdictDimensions maps, sorted by name. It answers "what did I actually
// change?" for the operator who has just received a batch of notifications.
func ChangedVerdictDimensions(before, current map[string]string) []string {
	var changed []string
	for name, value := range current {
		if before[name] != value {
			changed = append(changed, name)
		}
	}
	// A dimension present in one map and absent from the other is also a
	// change. It cannot happen within one version, but a downgrade after an
	// upgrade would otherwise report "nothing changed" while postings were
	// being re-judged.
	for name := range before {
		if _, ok := current[name]; !ok {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed
}

// canonicalKeywords reduces a keyword list to what the pre-filter can
// actually tell apart, so that a cosmetic edit cannot sweep the live board.
//
// Keywords are OR-matched as case-insensitive substrings, which makes case,
// order and repetition meaningless. Internal whitespace is deliberately left
// alone: the match is a plain substring test, so "machine  learning" with two
// spaces really does select different postings from "machine learning" and
// must count as a change.
func canonicalKeywords(keywords []string) string {
	return strings.Join(canonicalList(keywords, strings.ToLower), "\n")
}

// canonicalLocations reduces filter.locations to what the location pre-filter
// can tell apart. Accept entries go through the same normalisation the matcher
// applies, which is what makes "N/A" and "n a" one entry rather than two.
//
// Ordering is dropped because any matching entry accepts the posting: entry
// order only decides which of several places gets named in the notification,
// which is presentation rather than verdict.
func canonicalLocations(loc LocationConfig) string {
	// "" and "reject" mean the same thing to the matcher (only the pass
	// value is tested for), so they must not fingerprint differently.
	unmatched := strings.TrimSpace(loc.Unmatched)
	if unmatched == "" {
		unmatched = LocationUnmatchedReject
	}

	var b strings.Builder
	b.WriteString("unmatched=")
	b.WriteString(unmatched)
	b.WriteString("\naccept=")
	b.WriteString(strings.Join(canonicalList(loc.Accept, normalizeLocationEntry), "\n"))
	return b.String()
}

// canonicalList lowercases, trims, drops blanks, deduplicates and sorts a
// list of entries.
func canonicalList(entries []string, transform func(string) string) []string {
	seen := make(map[string]bool, len(entries))
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(transform(entry))
		if entry == "" || seen[entry] {
			continue
		}
		seen[entry] = true
		out = append(out, entry)
	}
	sort.Strings(out)
	return out
}

// normalizeLocationEntry applies the location matcher's own normalisation
// (see filter.normalizeLocation) without importing the filter package, which
// would be an import cycle.
//
// The two copies must agree, and a test asserts they do; the alternative -
// moving the matcher into config - would put the pre-filter's matching rules
// in the package that only describes them.
func normalizeLocationEntry(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	pendingSpace := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
			continue
		}
		pendingSpace = true
	}
	return b.String()
}

// MatchTierIndexFor returns the index of the tier covering score, where 0 is
// the highest tier, or -1 when no tiers are configured.
//
// The index is what makes tiers comparable between runs: a re-evaluated
// posting is re-announced only when it has moved into a *lower* index than the
// one it was announced at. Indices are deliberately recomputed against the
// current tier list rather than stored as an index, so editing matchTiers
// cannot leave a stored index pointing at a tier that no longer exists.
//
// It is a free function taking the tier list because the runner holds the
// tiers without the rest of the notification config, and it is the single
// implementation the emoji lookup in MatchTierFor also uses - which is what
// stops the emoji a notification is given from disagreeing with the tier a
// promotion is judged against.
func MatchTierIndexFor(tiers []MatchTier, score float64) int {
	for i, t := range tiers {
		if t.MinScore == nil || score >= *t.MinScore {
			return i
		}
	}
	// Unreachable for a validated config: validation requires a catch-all,
	// so some tier always matches. The last tier is the closest answer
	// available for a config that was never validated.
	if len(tiers) > 0 {
		return len(tiers) - 1
	}
	return -1
}

// MatchTierIndexFor is MatchTierIndexFor against the configured tiers.
func (n NtfyConfig) MatchTierIndexFor(score float64) int {
	return MatchTierIndexFor(n.MatchTiers, score)
}

// MatchTierImproves reports whether newScore lands in a strictly higher tier
// than oldScore, which is the only condition under which an already-announced
// posting is announced a second time.
//
// Both scores are placed against the same, current tier list, so an operator
// who edits matchTiers gets the comparison they would expect rather than one
// made against a boundary that no longer exists. With no tiers configured
// there is nothing to improve on, and the answer is no.
func MatchTierImproves(tiers []MatchTier, newScore, oldScore float64) bool {
	newIndex := MatchTierIndexFor(tiers, newScore)
	oldIndex := MatchTierIndexFor(tiers, oldScore)
	return newIndex >= 0 && oldIndex >= 0 && newIndex < oldIndex
}
