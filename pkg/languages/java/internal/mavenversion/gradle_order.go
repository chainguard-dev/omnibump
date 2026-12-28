package mavenversion

import (
	"regexp"
	"strings"
)

// Gradle ranks a version with an unrecognized qualifier, such as 4.0.0-preview,
// below the bare release, while Maven ranks it above. The Gradle functions use
// Gradle's rule when the numeric base is the same, and Maven's order otherwise.

var numericBase = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*`)

// GradleIsDowngrade is IsDowngrade with Gradle's ordering of qualifiers.
func GradleIsDowngrade(current, requested string) bool {
	if !isConcrete(current) || !isConcrete(requested) {
		return false
	}
	return compareGradle(requested, current) < 0
}

// GradleAtLeast is AtLeast with Gradle's ordering of qualifiers.
func GradleAtLeast(actual, want string) bool {
	if actual == want {
		return true
	}
	if !isConcrete(actual) || !isConcrete(want) {
		return false
	}
	return compareGradle(actual, want) >= 0
}

// GradleHighest is Highest with Gradle's ordering of qualifiers.
func GradleHighest(versions []string) string {
	var highest string
	for _, v := range versions {
		if !isConcrete(v) {
			continue
		}
		if highest == "" || compareGradle(v, highest) > 0 {
			highest = v
		}
	}
	return highest
}

// compareGradle orders a against b like compareVersions, except that when both
// share a numeric base, a bare release outranks a known pre-release, which
// outranks an unrecognized qualifier.
func compareGradle(a, b string) int {
	baseA, rankA := splitRank(a)
	baseB, rankB := splitRank(b)
	if trimZeros(baseA) == trimZeros(baseB) && rankA != rankB {
		if rankA < rankB {
			return -1
		}
		return 1
	}
	return compareVersions(a, b)
}

// splitRank returns the numeric base of v and the rank of its qualifier: 2 for
// a release, 1 for a qualifier Maven knows as a pre-release, 0 for anything else.
func splitRank(v string) (string, int) {
	base := numericBase.FindString(v)
	qualifier := strings.TrimLeft(v[len(base):], "-.")
	word := strings.ToLower(leadingLetters(qualifier))
	switch word {
	case "", "final", "ga", "release":
		return base, 2
	case "rc", "cr", "snapshot":
		return base, 1
	default:
		return base, 0
	}
}

// trimZeros drops trailing ".0" parts, so 4.0 and 4.0.0 share a numeric base.
func trimZeros(base string) string {
	for strings.HasSuffix(base, ".0") {
		base = strings.TrimSuffix(base, ".0")
	}
	return base
}

func leadingLetters(s string) string {
	for i, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return s[:i]
		}
	}
	return s
}
