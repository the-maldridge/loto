package core

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
)

var writeModes = []loto.Mode{loto.ModeWrite, loto.ModeWriteExclusive}
var readModes = []loto.Mode{loto.ModeRead}

// checkScopeLimits evaluates every limit of every scope the requested
// machines belong to against the in-flight locks, and reports every
// violation it finds. It never short-circuits: the point of the
// aggregated refusal is that one round trip tells the whole story.
func (e *Engine) checkScopeLimits(ctx context.Context, tx *gorm.DB, machineIDs []uint, req AcquireRequest, now time.Time) Refusals {
	var scopeIDs []uint
	if err := tx.Model(&loto.ScopeMember{}).Distinct().
		Where("machine_id IN ?", machineIDs).
		Pluck("scope_id", &scopeIDs).Error; err != nil {
		return Refusals{{Reason: "scope lookup failed: " + err.Error()}}
	}
	if len(scopeIDs) == 0 {
		return nil
	}

	var scopes []loto.Scope
	if err := tx.Where("id IN ?", scopeIDs).Find(&scopes).Error; err != nil {
		return Refusals{{Reason: "scope lookup failed: " + err.Error()}}
	}

	var refusals Refusals
	for _, s := range scopes {
		// The scope's population, and how many of the requested
		// machines are members of it.
		var population, requested int64
		if err := tx.Model(&loto.ScopeMember{}).
			Where("scope_id = ?", s.ID).Count(&population).Error; err != nil {
			refusals = append(refusals, Refusal{Scope: s.Name, Reason: "membership count failed: " + err.Error()})
			continue
		}
		if err := tx.Model(&loto.ScopeMember{}).
			Where("scope_id = ? AND machine_id IN ?", s.ID, machineIDs).Count(&requested).Error; err != nil {
			refusals = append(refusals, Refusal{Scope: s.Name, Reason: "membership count failed: " + err.Error()})
			continue
		}

		var writeDelta, readDelta int64
		if req.Mode.IsWrite() {
			writeDelta = requested
		} else {
			readDelta = requested
		}

		// The total write budget. Write-exclusive consumes it too.
		if s.WriteLimit != nil {
			held, err := heldCount(tx, s.ID, writeModes, "", now)
			if err != nil {
				refusals = append(refusals, Refusal{Scope: s.Name, Reason: "limit count failed: " + err.Error()})
			} else if allowed := s.WriteLimit.Allowed(int(population)); held+writeDelta > int64(allowed) {
				refusals = append(refusals, Refusal{
					Scope: s.Name,
					Reason: fmt.Sprintf("write limit %s exceeded: %d held + %d new > %d allowed across %d machines",
						limitString(*s.WriteLimit), held, writeDelta, allowed, population),
				})
			}
		}

		// Per-class sub-limits, enforced inside the total. A class
		// never exempts a lock from the write budget; it can only be
		// stricter.
		if req.WorkClass != "" {
			for _, cl := range s.ClassLimits {
				if cl.Class != req.WorkClass {
					continue
				}
				held, err := heldCount(tx, s.ID, writeModes, cl.Class, now)
				if err != nil {
					refusals = append(refusals, Refusal{Scope: s.Name, Reason: "limit count failed: " + err.Error()})
				} else if allowed := cl.Max.Allowed(int(population)); held+writeDelta > int64(allowed) {
					refusals = append(refusals, Refusal{
						Scope: s.Name,
						Reason: fmt.Sprintf("%s sub-limit %s exceeded: %d held + %d new > %d allowed",
							cl.Class, limitString(cl.Max), held, writeDelta, allowed),
					})
				}
			}
		}

		// The read budget, if the scope has one.
		if s.ReadLimit != nil {
			held, err := heldCount(tx, s.ID, readModes, "", now)
			if err != nil {
				refusals = append(refusals, Refusal{Scope: s.Name, Reason: "limit count failed: " + err.Error()})
			} else if allowed := s.ReadLimit.Allowed(int(population)); held+readDelta > int64(allowed) {
				refusals = append(refusals, Refusal{
					Scope: s.Name,
					Reason: fmt.Sprintf("read limit %s exceeded: %d held + %d new > %d allowed across %d machines",
						limitString(*s.ReadLimit), held, readDelta, allowed, population),
				})
			}
		}
	}
	return refusals
}

// heldCount counts in-flight locks of the given modes (optionally of
// one work class) across a scope's membership.
func heldCount(tx *gorm.DB, scopeID uint, modes []loto.Mode, class string, now time.Time) (int64, error) {
	q := tx.Table("locks").
		Joins("JOIN scope_members sm ON sm.machine_id = locks.machine_id").
		Where("sm.scope_id = ? AND (locks.expires_at IS NULL OR locks.expires_at > ?) AND locks.mode IN ?",
			scopeID, now, modes)
	if class != "" {
		q = q.Where("locks.work_class = ?", class)
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

func limitString(l loto.LimitValue) string {
	if l.Percent {
		return fmt.Sprintf("%d%%", l.Value)
	}
	return fmt.Sprintf("%d", l.Value)
}
