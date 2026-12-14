package verifier

import "strings"

// AnchorCoverage splits anchors into covered and missed against a diff
// (card #1695). Deterministic and advisory: an anchor is covered when at
// least one of its keywords (5+ chars, same extraction as exactRatio)
// appears verbatim in the diff; an anchor without keywords is covered
// only when its full text appears. Coverage reports evidence, it never
// gates (ADR 0006 §1).
func AnchorCoverage(anchors []string, diff string) (covered, missed []string) {
	diffLower := strings.ToLower(diff)
	for _, a := range anchors {
		hit := false
		words := words(a)
		if len(words) == 0 {
			hit = strings.Contains(diffLower, strings.ToLower(strings.TrimSpace(a)))
		}
		for _, w := range words {
			if strings.Contains(diffLower, strings.ToLower(w)) {
				hit = true
				break
			}
		}
		if hit {
			covered = append(covered, a)
		} else {
			missed = append(missed, a)
		}
	}
	return covered, missed
}
