package server

import (
	"net/http"
	"strconv"
	"time"

	"github.com/the-maldridge/webapp"
	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
)

// impact answers the plan-time question: what would this proposed
// configuration change do to the limits that are already in force? It
// writes nothing. Acquisition remains the only thing that changes
// state; impact exists so a change can be argued about before it is
// made, not after.
func impact(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req api.ImpactRequest
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "malformed request: "+err.Error())
			return
		}
		if req.Machine == nil && req.Scope == nil {
			writeError(w, http.StatusBadRequest, "propose a machine or a scope")
			return
		}

		report, err := evaluateImpact(a.DB.Raw(), req)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, report)
	}
}

// evaluateImpact computes the report for one proposal. A proposed
// machine is evaluated against every existing scope it would belong
// to; a proposed scope is evaluated against the whole fleet.
func evaluateImpact(d *gorm.DB, req api.ImpactRequest) (api.ImpactReport, error) {
	report := api.ImpactReport{}
	now := time.Now().UTC()

	switch {
	case req.Scope != nil:
		scope := loto.Scope{
			Name:        req.Scope.Name,
			Selectors:   req.Scope.Selectors,
			WriteLimit:  req.Scope.WriteLimit,
			ReadLimit:   req.Scope.ReadLimit,
			ClassLimits: req.Scope.ClassLimits,
		}
		imp, err := evaluateScope(d, scope, nil, now)
		if err != nil {
			return report, err
		}
		report.Scopes = append(report.Scopes, imp)

	case req.Machine != nil:
		var machines []loto.Machine
		if err := d.Find(&machines).Error; err != nil {
			return report, err
		}
		// The proposal replaces the named machine's labels; every
		// other machine keeps what it has.
		override := make(map[uint]loto.Labels, len(machines))
		named := false
		for _, m := range machines {
			if m.Name == req.Machine.Name {
				override[m.ID] = req.Machine.Labels
				named = true
			} else {
				override[m.ID] = m.Labels
			}
		}
		if !named {
			// A machine that does not exist yet: the proposal adds
			// it with the given labels.
			override[0] = req.Machine.Labels
		}

		var scopes []loto.Scope
		if err := d.Find(&scopes).Error; err != nil {
			return report, err
		}
		for _, s := range scopes {
			imp, err := evaluateScopeWithOverride(d, s, override, now)
			if err != nil {
				return report, err
			}
			if imp.Population == 0 {
				continue
			}
			report.Scopes = append(report.Scopes, imp)
		}
	}
	return report, nil
}

// evaluateScope computes one scope's impact from its live membership.
func evaluateScope(d *gorm.DB, scope loto.Scope, override map[uint]loto.Labels, now time.Time) (api.ScopeImpact, error) {
	if override == nil {
		override = map[uint]loto.Labels{}
	}
	var machines []loto.Machine
	if err := d.Find(&machines).Error; err != nil {
		return api.ScopeImpact{}, err
	}

	members := make([]uint, 0, len(machines))
	for _, m := range machines {
		labels, ok := override[m.ID]
		if !ok {
			labels = m.Labels
		}
		if loto.MatchesAny(scope.Selectors, labels) {
			members = append(members, m.ID)
		}
	}
	return tally(d, scope, members, now)
}

// evaluateScopeWithOverride computes one scope's impact under a
// proposed label state for the fleet.
func evaluateScopeWithOverride(d *gorm.DB, scope loto.Scope, override map[uint]loto.Labels, now time.Time) (api.ScopeImpact, error) {
	var machines []loto.Machine
	if err := d.Find(&machines).Error; err != nil {
		return api.ScopeImpact{}, err
	}

	members := make([]uint, 0, len(machines))
	for _, m := range machines {
		labels, ok := override[m.ID]
		if !ok {
			labels = m.Labels
		}
		if loto.MatchesAny(scope.Selectors, labels) {
			members = append(members, m.ID)
		}
	}
	// A not-yet-existing machine in the proposal contributes no held
	// locks but does contribute to the population.
	if _, proposed := override[0]; proposed && loto.MatchesAny(scope.Selectors, override[0]) {
		members = append(members, 0)
	}
	return tally(d, scope, members, now)
}

// tally counts the held locks over a member set and compares them
// against the scope's limits.
func tally(d *gorm.DB, scope loto.Scope, members []uint, now time.Time) (api.ScopeImpact, error) {
	imp := api.ScopeImpact{
		Scope:      scope.Name,
		Population: len(members),
	}

	if len(members) > 0 {
		// A scope can have more members than a query can bind, while
		// locks in flight are few: fetch those and filter here.
		var locks []loto.Lock
		if err := d.Where("expires_at IS NULL OR expires_at > ?", now).
			Find(&locks).Error; err != nil {
			return imp, err
		}
		member := make(map[uint]bool, len(members))
		for _, id := range members {
			member[id] = true
		}
		for _, l := range locks {
			if !member[l.MachineID] {
				continue
			}
			if l.Mode.IsWrite() {
				imp.HeldWrites++
			} else {
				imp.HeldReads++
			}
			if l.WorkClass != "" {
				if imp.HeldByClass == nil {
					imp.HeldByClass = map[string]int64{}
				}
				imp.HeldByClass[l.WorkClass]++
			}
		}
	}

	if scope.WriteLimit != nil {
		allowed := scope.WriteLimit.Allowed(len(members))
		imp.WriteLimit = limitString(*scope.WriteLimit)
		if imp.HeldWrites > int64(allowed) {
			imp.Violations = append(imp.Violations,
				limitString(*scope.WriteLimit)+" held writes would exceed the write limit ("+
					strconv.FormatInt(imp.HeldWrites, 10)+" in flight)")
		}
	}
	if scope.ReadLimit != nil {
		allowed := scope.ReadLimit.Allowed(len(members))
		imp.ReadLimit = limitString(*scope.ReadLimit)
		if imp.HeldReads > int64(allowed) {
			imp.Violations = append(imp.Violations,
				limitString(*scope.ReadLimit)+" held reads would exceed the read limit ("+
					strconv.FormatInt(imp.HeldReads, 10)+" in flight)")
		}
	}
	for _, cl := range scope.ClassLimits {
		allowed := cl.Max.Allowed(len(members))
		if held := imp.HeldByClass[cl.Class]; held > int64(allowed) {
			imp.Violations = append(imp.Violations,
				"class "+cl.Class+": "+limitString(cl.Max)+" permits "+strconv.Itoa(allowed)+
					" but "+strconv.FormatInt(held, 10)+" are in flight")
		}
	}
	if imp.Population == 0 {
		imp.Violations = append(imp.Violations, "scope matches no machines; the engine refuses locks while any scope is empty")
	}
	return imp, nil
}

// limitString renders a limit the way the refusal reports do.
func limitString(l loto.LimitValue) string {
	if l.Percent {
		return strconv.Itoa(l.Value) + "%"
	}
	return strconv.Itoa(l.Value)
}
