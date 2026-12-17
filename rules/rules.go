// Package rules maintains materialized scope membership.
//
// Selectors — defined in the parent package — define membership; the
// scope_members table caches the answer. The cache is rebuilt
// transactionally whenever its inputs change: a machine's labels or a
// scope's selectors. The lock path never evaluates a selector and
// never walks the fleet.
package rules

import (
	"context"

	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
)

// insertBatch bounds the rows in one INSERT. Each takes two bound
// parameters, and databases cap how many a statement may carry.
const insertBatch = 1000

// RebuildScope recomputes one scope's membership from its selectors.
// It is called whenever the scope's selectors change, inside the same
// transaction as the change itself, so the cache is never stale
// between transactions.
func RebuildScope(ctx context.Context, d *gorm.DB, scope *loto.Scope) error {
	var machines []loto.Machine
	if err := d.WithContext(ctx).Find(&machines).Error; err != nil {
		return err
	}

	members := make([]loto.ScopeMember, 0, len(machines))
	for _, m := range machines {
		if loto.MatchesAny(scope.Selectors, m.Labels) {
			members = append(members, loto.ScopeMember{ScopeID: scope.ID, MachineID: m.ID})
		}
	}

	return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("scope_id = ?", scope.ID).Delete(&loto.ScopeMember{}).Error; err != nil {
			return err
		}
		if len(members) == 0 {
			return nil
		}
		return tx.CreateInBatches(members, insertBatch).Error
	})
}

// RebuildMachine recomputes which scopes one machine belongs to, after
// its labels change. Only that machine's rows are rewritten, so the
// cost follows the number of scopes, not the size of the fleet.
func RebuildMachine(ctx context.Context, d *gorm.DB, machine *loto.Machine) error {
	var scopes []loto.Scope
	if err := d.WithContext(ctx).Find(&scopes).Error; err != nil {
		return err
	}

	members := make([]loto.ScopeMember, 0, len(scopes))
	for _, s := range scopes {
		if loto.MatchesAny(s.Selectors, machine.Labels) {
			members = append(members, loto.ScopeMember{ScopeID: s.ID, MachineID: machine.ID})
		}
	}

	return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("machine_id = ?", machine.ID).Delete(&loto.ScopeMember{}).Error; err != nil {
			return err
		}
		if len(members) == 0 {
			return nil
		}
		return tx.CreateInBatches(members, insertBatch).Error
	})
}

// EmptyScopes returns the names of scopes whose selectors match no
// machines. An empty match is a genuine misconfiguration — a typo'd
// selector — and the engine refuses locks while any scope is empty,
// because silently locking into a scope with no policy protection is
// the dangerous outcome.
func EmptyScopes(ctx context.Context, d *gorm.DB) ([]string, error) {
	var scopes []loto.Scope
	if err := d.WithContext(ctx).Find(&scopes).Error; err != nil {
		return nil, err
	}

	var empty []string
	for _, s := range scopes {
		var n int64
		if err := d.WithContext(ctx).Model(&loto.ScopeMember{}).
			Where("scope_id = ?", s.ID).Count(&n).Error; err != nil {
			return nil, err
		}
		if n == 0 {
			empty = append(empty, s.Name)
		}
	}
	return empty, nil
}
