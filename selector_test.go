package loto_test

import (
	"testing"

	"github.com/the-maldridge/loto"
)

func TestSelectorMatches(t *testing.T) {
	labels := loto.Labels{"role": "web", "env": "prod", "canary": ""}

	cases := []struct {
		name     string
		selector loto.Selector
		want     bool
	}{
		{"empty selector matches everything", loto.Selector{}, true},
		{"matchLabels hit", loto.Selector{MatchLabels: map[string]string{"role": "web"}}, true},
		{"matchLabels miss", loto.Selector{MatchLabels: map[string]string{"role": "db"}}, false},
		{"matchLabels partial", loto.Selector{MatchLabels: map[string]string{"role": "web", "env": "dev"}}, false},
		{"In hit", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "role", Operator: "In", Values: []string{"web", "api"}}}}, true},
		{"In miss", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "role", Operator: "In", Values: []string{"db"}}}}, false},
		{"In absent key", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "zone", Operator: "In", Values: []string{"a"}}}}, false},
		{"NotIn present", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "role", Operator: "NotIn", Values: []string{"web"}}}}, false},
		{"NotIn absent key", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "zone", Operator: "NotIn", Values: []string{"a"}}}}, true},
		{"Exists", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "canary", Operator: "Exists"}}}, true},
		{"DoesNotExist", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "canary", Operator: "DoesNotExist"}}}, false},
		{"unknown operator never matches", loto.Selector{MatchExpressions: []loto.SelectorRequirement{{Key: "role", Operator: "Regexp", Values: []string{"w.*"}}}}, false},
		{"conjunction of labels and expressions", loto.Selector{
			MatchLabels:      map[string]string{"env": "prod"},
			MatchExpressions: []loto.SelectorRequirement{{Key: "role", Operator: "In", Values: []string{"web"}}},
		}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.selector.Matches(labels); got != tc.want {
				t.Fatalf("Matches(%v) = %v, want %v", labels, got, tc.want)
			}
		})
	}
}

func TestMatchesAnyIsUnion(t *testing.T) {
	labels := loto.Labels{"role": "web"}
	selectors := loto.SelectorList{
		{MatchLabels: map[string]string{"role": "db"}},
		{MatchLabels: map[string]string{"role": "web"}},
	}
	if !loto.MatchesAny(selectors, labels) {
		t.Fatal("union should match when any selector matches")
	}
	if loto.MatchesAny(loto.SelectorList{}, labels) {
		t.Fatal("empty selector list should match nothing")
	}
}

func TestLimitValueAllowed(t *testing.T) {
	cases := []struct {
		limit      loto.LimitValue
		population int
		want       int
	}{
		{loto.LimitValue{Value: 3}, 100, 3},
		{loto.LimitValue{Percent: true, Value: 10}, 15, 1},
		{loto.LimitValue{Percent: true, Value: 10}, 10, 1},
		{loto.LimitValue{Percent: true, Value: 100}, 7, 7},
		{loto.LimitValue{Percent: true, Value: 20}, 3, 0},
	}
	for _, tc := range cases {
		if got := tc.limit.Allowed(tc.population); got != tc.want {
			t.Fatalf("Allowed(%d) with %+v = %d, want %d", tc.population, tc.limit, got, tc.want)
		}
	}
}

func TestLimitValueValid(t *testing.T) {
	absolute := loto.LimitValue{Value: 5}
	percent := loto.LimitValue{Percent: true, Value: 50}
	negative := loto.LimitValue{Value: -1}
	overHundred := loto.LimitValue{Percent: true, Value: 101}
	if !absolute.Valid() || !percent.Valid() {
		t.Fatal("well-formed limits should be valid")
	}
	if negative.Valid() || overHundred.Valid() {
		t.Fatal("malformed limits should be invalid")
	}
}

func TestModeIsWrite(t *testing.T) {
	if !loto.ModeWrite.IsWrite() || !loto.ModeWriteExclusive.IsWrite() || loto.ModeRead.IsWrite() {
		t.Fatal("write and write-exclusive consume the write budget; read does not")
	}
	if !loto.ModeWrite.Valid() || loto.Mode("sideways").Valid() {
		t.Fatal("mode validation is wrong")
	}
}
