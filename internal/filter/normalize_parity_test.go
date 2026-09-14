package filter

import (
	"testing"

	"github.com/Erik-Schuetze/go-get-a-job/internal/config"
)

// configCanonicalLocations returns the canonical form config derives for a
// single accept entry, which is the only way a test in this package can reach
// it: the function itself is unexported there, and config cannot import filter
// to reuse normalizeLocation without an import cycle.
func configCanonicalLocations(entries ...string) string {
	return config.Config{
		Filter: config.FilterConfig{
			Locations: config.LocationConfig{Accept: entries},
		},
	}.VerdictDimensions()[config.DimensionLocations]
}

// TestNormalizeLocationEntry_ParityWithNormalizeLocation exists because
// normalizeLocationEntry is a deliberate copy of normalizeLocation: config
// cannot import filter, and moving the location matcher into config would put
// the pre-filter's matching rules in the package that only describes them.
//
// The two must agree, because a disagreement is silent. If config normalised a
// location differently, a cosmetic edit could look like a real one - or worse,
// a real edit could look cosmetic - and the operator would get either a
// surprise batch of notifications or none at all.
func TestNormalizeLocationEntry_ParityWithNormalizeLocation(t *testing.T) {
	entries := []string{
		"Germany",
		"GERMANY",
		"  germany  ",
		"Berlin / Germany",
		"berlin,germany",
		"N/A",
		"n a",
		"Remote - Canada",
		"remote;canada",
		"München, DE",
		"EMEA-2",
		"US",
		"",
		"  ",
		"---",
	}

	for _, a := range entries {
		for _, b := range entries {
			// Two labels are interchangeable to the pre-filter exactly when
			// they normalise to the same string.
			matcherAgrees := normalizeLocation(a) == normalizeLocation(b)
			configAgrees := configCanonicalLocations(a) == configCanonicalLocations(b)

			if matcherAgrees != configAgrees {
				t.Errorf("normalisation disagrees for %q vs %q: matcher says equal=%v, config fingerprint says equal=%v",
					a, b, matcherAgrees, configAgrees)
			}
		}
	}
}
