// Package txn holds the locking rules that make loto's transactions
// safe on PostgreSQL. SQLite serializes every write transaction
// already (webapp opens them immediate) and its driver drops FOR
// UPDATE, so there all of this costs nothing.
//
// Locks are always taken in this order, which is what keeps them from
// deadlocking: the configuration lock, then machine rows by id, then
// scope rows by id.
package txn

import (
	"context"
	"database/sql"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// configKey names the PostgreSQL advisory lock over configuration.
const configKey int64 = 0x6c6f746f // "loto"

// Run runs fn in a transaction. On PostgreSQL it asks for read
// committed, whatever the server's default: each statement after a
// lock wait has to see what the previous holder committed.
func Run(ctx context.Context, d *gorm.DB, fn func(tx *gorm.DB) error) error {
	var opts []*sql.TxOptions
	if isPostgres(d) {
		opts = append(opts, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	return d.WithContext(ctx).Transaction(fn, opts...)
}

// Config runs a transaction that changes configuration. It excludes
// other configuration writes and all acquisitions: membership is a
// cache of the whole fleet and every scope, and rows not yet inserted
// cannot be row locked.
func Config(ctx context.Context, d *gorm.DB, fn func(tx *gorm.DB) error) error {
	return advisory(ctx, d, "SELECT pg_advisory_xact_lock(?)", fn)
}

// Acquisition runs a transaction that reads configuration to create
// locks. Acquisitions share the configuration lock with each other and
// are ordered among themselves by row locks.
func Acquisition(ctx context.Context, d *gorm.DB, fn func(tx *gorm.DB) error) error {
	return advisory(ctx, d, "SELECT pg_advisory_xact_lock_shared(?)", fn)
}

// ForUpdate locks the rows the query returns until the transaction
// ends. Order the query by id.
func ForUpdate(tx *gorm.DB) *gorm.DB {
	return tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate})
}

func advisory(ctx context.Context, d *gorm.DB, query string, fn func(tx *gorm.DB) error) error {
	return Run(ctx, d, func(tx *gorm.DB) error {
		if isPostgres(tx) {
			if err := tx.Exec(query, configKey).Error; err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

func isPostgres(d *gorm.DB) bool {
	return d.Dialector.Name() == "postgres"
}
