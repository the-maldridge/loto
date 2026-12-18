// Package core is the lock engine: the transactional rules by which
// locks are acquired, renewed, released, and reaped. It knows the
// data model and the membership cache, and nothing about HTTP,
// sessions, or permissions — deciding *who* may ask is the server
// layer's job.
//
// Invariants the engine enforces, all inside one transaction per
// request:
//
//   - Mode compatibility per machine: read coexists with everything,
//     write excludes other writes, write-exclusive takes and holds
//     the machine alone.
//   - Scope limits: every limit of every scope a requested machine
//     belongs to is evaluated against in-flight locks.
//   - All-or-nothing: a refused request leaves no partial state, and
//     the refusal reports *every* failed check, not just the first.
//   - An empty scope refuses locks: a selector matching nothing is a
//     misconfiguration, and locking into a scope with no policy
//     protection is the dangerous outcome.
//   - Force (humans only) skips limits and compatibility and cancels
//     the locks it overrides, with audited snapshots.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/internal/txn"
	"github.com/the-maldridge/loto/rules"
)

// Engine is the lock engine over one database handle.
type Engine struct {
	db  *gorm.DB
	now func() time.Time

	// checker resolves a scope's checker configuration to a Checker.
	// Nil means webhooks, per loto.CheckerConfig.
	checker func(loto.CheckerConfig) Checker
}

// New builds an engine over d.
func New(d *gorm.DB) *Engine {
	return &Engine{db: d, now: time.Now}
}

// WithClock replaces the engine's clock. It exists for tests;
// production code never calls it.
func (e *Engine) WithClock(now func() time.Time) *Engine {
	e.now = now
	return e
}

// WithCheckerFactory installs the resolver that turns a scope's
// checker configuration into a Checker. It exists for tests;
// production installs nothing and gets webhooks.
func (e *Engine) WithCheckerFactory(f func(loto.CheckerConfig) Checker) *Engine {
	e.checker = f
	return e
}

// clock is the engine's instant, always in UTC. SQLite stores times as
// text and compares them as text, which orders correctly only when
// every value carries the same offset.
func (e *Engine) clock() time.Time {
	return e.now().UTC()
}

// Refusal is one failed check in a refused acquisition: the machine
// or scope it concerns, and why.
type Refusal struct {
	Machine string `json:"machine,omitempty"`
	Scope   string `json:"scope,omitempty"`
	Reason  string `json:"reason"`

	// Permanent marks a refusal that waiting cannot cure: the request
	// itself is wrong, as opposed to the fleet being busy. A caller that
	// retries a refused acquisition must not retry these.
	Permanent bool `json:"permanent,omitempty"`
}

// Refusals is the aggregated report of every check that failed.
// Acquisition never short-circuits: an operator mid-incident learns
// everything wrong in one round trip, not one violation at a time.
type Refusals []Refusal

func (r Refusals) Error() string {
	parts := make([]string, 0, len(r))
	for _, x := range r {
		switch {
		case x.Machine != "" && x.Scope != "":
			parts = append(parts, fmt.Sprintf("%s/%s: %s", x.Machine, x.Scope, x.Reason))
		case x.Machine != "":
			parts = append(parts, fmt.Sprintf("%s: %s", x.Machine, x.Reason))
		case x.Scope != "":
			parts = append(parts, fmt.Sprintf("scope %s: %s", x.Scope, x.Reason))
		default:
			parts = append(parts, x.Reason)
		}
	}
	return "acquisition refused: " + strings.Join(parts, "; ")
}

// AcquireRequest is one all-or-nothing request to lock a set of
// machines.
type AcquireRequest struct {
	// Machines names the machines to lock. Every name must exist.
	Machines []string

	Mode      loto.Mode
	WorkClass string
	Reason    string

	Holder     string
	HolderKind loto.HolderKind

	// TTL is required for machine holders and ignored (nil expiry)
	// for human holders, whose locks live until released.
	TTL time.Duration

	// Force skips limits and compatibility and cancels conflicting
	// locks. Humans only; the engine rejects it otherwise.
	Force bool

	// OnlyMachine, when set, is the one machine this holder may lock:
	// a host authenticated as itself.
	OnlyMachine string
}

// AcquireResult reports what a successful acquisition created and,
// for forced acquisitions, what it cancelled.
type AcquireResult struct {
	Locks     []loto.Lock
	Cancelled []loto.Lock
}

// Acquire locks every named machine or none.
func (e *Engine) Acquire(ctx context.Context, req AcquireRequest) (*AcquireResult, error) {
	if err := validate(req); err != nil {
		return nil, err
	}
	// Refused before anything is looked up or any checker is asked: the
	// caller has no business with those machines.
	if err := selfOnly(req); err != nil {
		return nil, err
	}

	names := dedup(req.Machines)

	// External checks run before any transaction opens, and only for
	// acquisitions that are not forced: a bolt cutter does not wait
	// for anyone's opinion.
	var checkRefusals Refusals
	if !req.Force {
		checkRefusals = e.runChecks(ctx, names, req)
	}

	if len(checkRefusals) > 0 {
		// The request is already dead. Evaluate the limits anyway so
		// the operator sees every problem in one report, then refuse.
		// The transaction never writes, so rolling it back is bookkeeping.
		var limitRefusals Refusals
		e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			limitRefusals = e.reportOnlyLimits(ctx, tx, names, req)
			return errReportOnly
		})
		return nil, append(checkRefusals, limitRefusals...)
	}

	var result *AcquireResult
	err := txn.Acquisition(ctx, e.db, func(tx *gorm.DB) error {
		var err error
		result, err = e.acquire(ctx, tx, names, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// errReportOnly rolls back the report-only transaction that collects
// limit refusals for an already-refused acquisition. Nothing inside it
// writes, so the rollback discards nothing.
var errReportOnly = errors.New("loto: report-only transaction")

// reportOnlyLimits evaluates scope limits for machines the request
// names, without creating anything. It feeds the aggregated refusal
// report when external checks have already refused the request.
func (e *Engine) reportOnlyLimits(ctx context.Context, tx *gorm.DB, names []string, req AcquireRequest) Refusals {
	var machines []loto.Machine
	if err := tx.Where("name IN ?", names).Find(&machines).Error; err != nil {
		return Refusals{{Reason: fmt.Sprintf("limit preflight failed: %v", err)}}
	}
	ids := make([]uint, 0, len(machines))
	for _, m := range machines {
		ids = append(ids, m.ID)
	}
	return e.checkScopeLimits(ctx, tx, ids, req, e.clock())
}

func validate(req AcquireRequest) error {
	switch {
	case len(req.Machines) == 0:
		return errors.New("no machines named")
	case len(dedup(req.Machines)) != len(req.Machines):
		return errors.New("duplicate machine in request")
	case !req.Mode.Valid():
		return fmt.Errorf("invalid mode %q", req.Mode)
	case strings.TrimSpace(req.Reason) == "":
		return errors.New("a reason is mandatory")
	case strings.TrimSpace(req.Holder) == "":
		return errors.New("a holder is mandatory")
	case req.HolderKind != loto.HolderHuman && req.HolderKind != loto.HolderMachine:
		return fmt.Errorf("invalid holder kind %q", req.HolderKind)
	case req.HolderKind == loto.HolderMachine && req.TTL <= 0:
		return errors.New("machine locks require a TTL")
	case req.Force && req.HolderKind != loto.HolderHuman:
		return errors.New("only humans may force")
	case !req.Mode.IsWrite() && req.WorkClass != "":
		return errors.New("read locks carry no work class")
	}
	return nil
}

// selfOnly refuses every machine other than the one a restricted
// holder is.
func selfOnly(req AcquireRequest) error {
	if req.OnlyMachine == "" {
		return nil
	}
	var refusals Refusals
	for _, name := range req.Machines {
		if name != req.OnlyMachine {
			refusals = append(refusals, Refusal{
				Machine:   name,
				Reason:    fmt.Sprintf("host %s may only lock itself", req.OnlyMachine),
				Permanent: true,
			})
		}
	}
	if len(refusals) > 0 {
		return refusals
	}
	return nil
}

func (e *Engine) acquire(ctx context.Context, tx *gorm.DB, names []string, req AcquireRequest) (*AcquireResult, error) {
	var refusals Refusals

	// An empty scope is a misconfiguration, and the whole acquisition
	// is refused while any scope matches nothing.
	empty, err := rules.EmptyScopes(ctx, tx)
	if err != nil {
		return nil, err
	}
	for _, name := range empty {
		refusals = append(refusals, Refusal{
			Scope:  name,
			Reason: "scope matches no machines; refusing locks until the selectors are fixed",
		})
	}

	// Every named machine must exist.
	var machines []loto.Machine
	// Locking the rows holds off every other request for these machines
	// until this one commits.
	if err := txn.ForUpdate(tx).Where("name IN ?", names).Order("id").Find(&machines).Error; err != nil {
		return nil, err
	}
	byName := make(map[string]loto.Machine, len(machines))
	for _, m := range machines {
		byName[m.Name] = m
	}
	for _, name := range names {
		if _, ok := byName[name]; !ok {
			refusals = append(refusals, Refusal{Machine: name, Reason: "unknown machine", Permanent: true})
		}
	}
	// Unknown machines do not stop the evaluation of the rest: the
	// refusal aggregates everything wrong in one report. Only a
	// request with no known machines at all ends here.
	if len(machines) == 0 {
		return nil, refusals
	}

	ids := make([]uint, 0, len(machines))
	for _, m := range machines {
		ids = append(ids, m.ID)
	}

	// Lock the touched scopes too, so that two requests for different
	// machines cannot both fit under the same limit.
	var scopes []loto.Scope
	if err := txn.ForUpdate(tx).
		Where("id IN (?)", tx.Model(&loto.ScopeMember{}).Select("scope_id").Where("machine_id IN ?", ids)).
		Order("id").Find(&scopes).Error; err != nil {
		return nil, err
	}

	// Read the clock only now: any wait for the locks above is over.
	now := e.clock()

	// In-flight locks on the requested machines. Held-ness is
	// derived: the row exists and the TTL has not passed.
	var held []loto.Lock
	if err := tx.Where("machine_id IN ? AND (expires_at IS NULL OR expires_at > ?)", ids, now).
		Find(&held).Error; err != nil {
		return nil, err
	}
	byMachine := make(map[uint][]loto.Lock)
	for _, l := range held {
		byMachine[l.MachineID] = append(byMachine[l.MachineID], l)
	}

	// The work class must exist in the global registry.
	if req.WorkClass != "" {
		var n int64
		if err := tx.Model(&loto.WorkClass{}).Where("name = ?", req.WorkClass).Count(&n).Error; err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fmt.Errorf("unknown work class %q", req.WorkClass)
		}
	}

	// Mode compatibility, or cancellation under force.
	var cancelled []loto.Lock
	for _, m := range machines {
		conflicts := conflictingLocks(byMachine[m.ID], req.Mode)
		if req.Force {
			cancelled = append(cancelled, conflicts...)
			continue
		}
		for _, c := range conflicts {
			refusals = append(refusals, Refusal{
				Machine: m.Name,
				Reason: fmt.Sprintf("held by %s (%s lock since %s)",
					c.Holder, c.Mode, c.AcquiredAt.UTC().Format(time.RFC3339)),
			})
		}
	}

	// Scope limits. Force skips them: an incident seizes machines
	// regardless of budget.
	if !req.Force {
		refusals = append(refusals, e.checkScopeLimits(ctx, tx, ids, req, now)...)
	}

	if len(refusals) > 0 {
		return nil, refusals
	}

	result := &AcquireResult{}

	// Force cancels the locks it overrides, with a snapshot in the
	// event so the audit trail records what was cut.
	for _, c := range cancelled {
		detail, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		if err := tx.Delete(&loto.Lock{}, c.ID).Error; err != nil {
			return nil, err
		}
		if err := writeEvent(tx, &c, loto.EventForceCancelled, req.Holder, now, string(detail)); err != nil {
			return nil, err
		}
		result.Cancelled = append(result.Cancelled, c)
	}

	for _, m := range machines {
		lock := loto.Lock{
			MachineID:  m.ID,
			Holder:     req.Holder,
			HolderKind: req.HolderKind,
			Mode:       req.Mode,
			WorkClass:  req.WorkClass,
			Reason:     req.Reason,
			AcquiredAt: now,
			UpdatedAt:  now,
		}
		if req.HolderKind == loto.HolderMachine {
			exp := now.Add(req.TTL)
			lock.ExpiresAt = &exp
		}
		if err := tx.Create(&lock).Error; err != nil {
			return nil, err
		}
		if err := writeEvent(tx, &lock, loto.EventAcquired, req.Holder, now, ""); err != nil {
			return nil, err
		}
		result.Locks = append(result.Locks, lock)
	}

	return result, nil
}

// conflictingLocks returns the held locks on one machine that the
// requested mode cannot coexist with.
func conflictingLocks(held []loto.Lock, mode loto.Mode) []loto.Lock {
	var out []loto.Lock
	for _, l := range held {
		switch mode {
		case loto.ModeRead:
			// Reads coexist with everything.
		case loto.ModeWrite:
			if l.Mode.IsWrite() {
				out = append(out, l)
			}
		case loto.ModeWriteExclusive:
			out = append(out, l)
		}
	}
	return out
}

func writeEvent(tx *gorm.DB, lock *loto.Lock, action, actor string, at time.Time, detail string) error {
	id := lock.ID
	return tx.Create(&loto.LockEvent{
		LockID:    &id,
		MachineID: lock.MachineID,
		Action:    action,
		Actor:     actor,
		At:        at,
		Detail:    detail,
	}).Error
}

func dedup(names []string) []string {
	out := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
