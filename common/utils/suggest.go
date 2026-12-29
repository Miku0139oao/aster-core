package utils

import (
	"strings"
)

const maxSuggestionDistance = 2

var suggestionSeparators = strings.NewReplacer("-", "", "_", "")

// ClosestName returns the candidate a misspelled name most likely stands for,
// or an empty string when none is close enough. A candidate qualifies when it
// differs only in case and in "-" or "_", or by at most two single-character
// edits. Earlier candidates win ties.
func ClosestName(name string, candidates []string) string {
	normalized := suggestionSeparators.Replace(strings.ToLower(name))
	if normalized == "" {
		return ""
	}
	for _, candidate := range candidates {
		if suggestionSeparators.Replace(strings.ToLower(candidate)) == normalized {
			return candidate
		}
	}
	best, bestDistance := "", maxSuggestionDistance+1
	for _, candidate := range candidates {
		distance := editDistance(strings.ToLower(name), strings.ToLower(candidate))
		// A short name is unrelated once most of its characters differ.
		if distance < bestDistance && distance < len(name) && distance < len(candidate) {
			best, bestDistance = candidate, distance
		}
	}
	return best
}

func editDistance(a, b string) int {
	if diff := len(a) - len(b); diff > maxSuggestionDistance || -diff > maxSuggestionDistance {
		return maxSuggestionDistance + 1
	}
	previous := make([]int, len(b)+1)
	current := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
		}
		previous, current = current, previous
	}
	return previous[len(b)]
}
