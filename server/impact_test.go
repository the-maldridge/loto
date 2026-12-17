package server

import (
	"fmt"
	"testing"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
)

// The preview must work for a scope with more members than one query
// can bind, and still count only the locks inside it.
func TestImpactLargeScope(t *testing.T) {
	const fleet = 70000
	a := newUIApp(t)
	machines := make([]loto.Machine, fleet)
	for i := range machines {
		machines[i] = loto.Machine{Name: fmt.Sprint("m", i), Labels: loto.Labels{"in": "yes"}}
	}
	machines[0].Labels = loto.Labels{"in": "no"}
	if err := a.DB.Raw().CreateInBatches(machines, 1000).Error; err != nil {
		t.Fatal(err)
	}
	acquireLock(t, a, "m0", "outside")
	acquireLock(t, a, "m1", "inside")

	report, err := evaluateImpact(a.DB.Raw(), api.ImpactRequest{Scope: &api.ScopeParams{
		Name:      "big",
		Selectors: loto.SelectorList{{MatchLabels: map[string]string{"in": "yes"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Scopes[0]; got.Population != fleet-1 || got.HeldWrites != 1 {
		t.Fatalf("population %d, held writes %d; want %d and 1", got.Population, got.HeldWrites, fleet-1)
	}
}
