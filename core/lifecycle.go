package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/internal/txn"
)

// Renew extends a still-held lock's TTL. Renewing an expired lock
// fails and the holder must re-acquire, re-passing every rule: a
// machine that missed a renewal is exactly the broken-limb case where
// re-acquiring is the safe behavior. There is no grace window.
func (e *Engine) Renew(ctx context.Context, lockID uint, actor string, ttl time.Duration) (*loto.Lock, error) {
	if ttl <= 0 {
		return nil, errors.New("TTL must be positive")
	}

	var result *loto.Lock
	err := txn.Run(ctx, e.db, func(tx *gorm.DB) error {
		lock, err := lockForChange(tx, lockID)
		if err != nil {
			return err
		}
		now := e.clock()
		if !lock.Held(now) {
			return fmt.Errorf("lock %d is no longer held; re-acquire", lockID)
		}
		if lock.Holder != actor {
			return fmt.Errorf("lock %d is held by %s", lockID, lock.Holder)
		}

		exp := now.Add(ttl)
		res := tx.Model(&lock).
			Updates(map[string]any{"expires_at": exp, "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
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

// lockForChange locks the machine a lock is on, then reads the lock,
// so that renewal and release take their turn with acquisitions.
func lockForChange(tx *gorm.DB, lockID uint) (loto.Lock, error) {
	var lock loto.Lock
	if err := tx.First(&lock, lockID).Error; err != nil {
		return lock, err
	}
	var machine []loto.Machine
	if err := txn.ForUpdate(tx).Where("id = ?", lock.MachineID).Find(&machine).Error; err != nil {
		return lock, err
	}
	// Read again: it may have gone while waiting for the machine.
	lock = loto.Lock{}
	err := tx.First(&lock, lockID).Error
	return lock, err
}

// Release removes a lock. The actor must be the holder unless any is
// set; the server layer gates that widening behind
// LOTO:RELEASE-ANY.
func (e *Engine) Release(ctx context.Context, lockID uint, actor string, any bool) error {
	return txn.Run(ctx, e.db, func(tx *gorm.DB) error {
		lock, err := lockForChange(tx, lockID)
		if err != nil {
			return err
		}
		now := e.clock()
		if lock.Holder != actor && !any {
			return fmt.Errorf("lock %d is held by %s", lockID, lock.Holder)
		}
		res := tx.Delete(&loto.Lock{}, lockID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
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
	err := txn.Run(ctx, e.db, func(tx *gorm.DB) error {
		var expired []loto.Lock
		if err := tx.Where("expires_at IS NOT NULL AND expires_at <= ?", now).
			Order("id").Find(&expired).Error; err != nil {
			return err
		}
		for _, lock := range expired {
			// The condition is rechecked against the row as it is now:
			// another replica may have reaped it, or a renewal extended
			// it, since it was read.
			res := tx.Where("expires_at <= ?", now).Delete(&loto.Lock{}, lock.ID)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				continue
			}
			if err := writeEvent(tx, &lock, loto.EventExpired, lock.Holder, now, ""); err != nil {
				return err
			}
			reaped = append(reaped, lock)
		}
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
	return txn.Config(ctx, e.db, func(tx *gorm.DB) error {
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
