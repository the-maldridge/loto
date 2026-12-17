package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
)

// Renew extends a still-held lock's TTL. Renewing an expired lock
// fails and the holder must re-acquire, re-passing every rule: a
// machine that missed a renewal is exactly the broken-limb case where
// re-acquiring is the safe behavior. There is no grace window.
func (e *Engine) Renew(ctx context.Context, lockID uint, actor string, ttl time.Duration) (*loto.Lock, error) {
	if ttl <= 0 {
		return nil, errors.New("TTL must be positive")
	}

	now := e.clock()
	var result *loto.Lock
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var lock loto.Lock
		if err := tx.First(&lock, lockID).Error; err != nil {
			return err
		}
		if !lock.Held(now) {
			return fmt.Errorf("lock %d is no longer held; re-acquire", lockID)
		}
		if lock.Holder != actor {
			return fmt.Errorf("lock %d is held by %s", lockID, lock.Holder)
		}

		exp := now.Add(ttl)
		if err := tx.Model(&lock).
			Updates(map[string]any{"expires_at": exp, "updated_at": now}).Error; err != nil {
			return err
		}
		lock.ExpiresAt = &exp
		lock.UpdatedAt = now
		if err := writeEvent(tx, &lock, loto.EventRenewed, actor, now, ""); err != nil {
			return err
		}
		result = &lock
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Release removes a lock. The actor must be the holder unless any is
// set; the server layer gates that widening behind
// LOTO:RELEASE-ANY.
func (e *Engine) Release(ctx context.Context, lockID uint, actor string, any bool) error {
	now := e.clock()
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var lock loto.Lock
		if err := tx.First(&lock, lockID).Error; err != nil {
			return err
		}
		if lock.Holder != actor && !any {
			return fmt.Errorf("lock %d is held by %s", lockID, lock.Holder)
		}
		if err := tx.Delete(&loto.Lock{}, lockID).Error; err != nil {
			return err
		}
		return writeEvent(tx, &lock, loto.EventReleased, actor, now, "")
	})
}

// ReapExpired deletes locks whose TTL has passed and writes their
// expiry events. It is pure bookkeeping: held-ness is derived from
// the clock, so an expired lock stops counting the instant its TTL
// passes, whether or not the reaper has run.
func (e *Engine) ReapExpired(ctx context.Context) ([]loto.Lock, error) {
	now := e.clock()

	var reaped []loto.Lock
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var expired []loto.Lock
		if err := tx.Where("expires_at IS NOT NULL AND expires_at <= ?", now).
			Find(&expired).Error; err != nil {
			return err
		}
		for _, lock := range expired {
			if err := tx.Delete(&loto.Lock{}, lock.ID).Error; err != nil {
				return err
			}
			if err := writeEvent(tx, &lock, loto.EventExpired, lock.Holder, now, ""); err != nil {
				return err
			}
		}
		reaped = expired
		return nil
	})
	if err != nil {
		return nil, err
	}
	return reaped, nil
}

// NormalizeTimes rewrites the times on lock rows to UTC. Rows written
// with a local offset would otherwise compare wrongly against the
// engine's UTC instants, so it runs at startup before any request. It
// is idempotent.
func (e *Engine) NormalizeTimes(ctx context.Context) error {
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locks []loto.Lock
		if err := tx.Find(&locks).Error; err != nil {
			return err
		}
		for _, l := range locks {
			cols := map[string]any{
				"acquired_at": l.AcquiredAt.UTC(),
				"updated_at":  l.UpdatedAt.UTC(),
			}
			if l.ExpiresAt != nil {
				cols["expires_at"] = l.ExpiresAt.UTC()
			}
			if err := tx.Model(&loto.Lock{}).Where("id = ?", l.ID).UpdateColumns(cols).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
