package loto

import (
	"slices"
)

// Matches reports whether the selector admits the label set, with
// Kubernetes semantics: MatchLabels are equalities, and In/NotIn test
// a key's value (NotIn is satisfied by an absent key) while
// Exists/DoesNotExist test presence. An empty selector matches
// everything; that is why empty scopes are refused rather than
// trusted.
func (s Selector) Matches(labels Labels) bool {
	for k, v := range s.MatchLabels {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	for _, expr := range s.MatchExpressions {
		got, ok := labels[expr.Key]
		switch expr.Operator {
		case "In":
			if !ok || !containsString(expr.Values, got) {
				return false
			}
		case "NotIn":
			if containsString(expr.Values, got) {
				return false
			}
		case "Exists":
			if !ok {
				return false
			}
		case "DoesNotExist":
			if ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// MatchesAny reports whether any selector in the list admits the
// label set. Membership is a union; there is no ordering.
func MatchesAny(selectors SelectorList, labels Labels) bool {
	for _, s := range selectors {
		if s.Matches(labels) {
			return true
		}
	}
	return false
}

func containsString(values []string, v string) bool {
	return slices.Contains(values, v)
}
