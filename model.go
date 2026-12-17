// Package loto is the data model for the lock-out/tag-out service:
// machines carry labels, scopes claim machines by selector and bound
// the write work in flight across their membership, and locks are
// live-state rows whose history lives in an append-only event log.
//
// The model deliberately knows nothing about HTTP, authentication, or
// the framework; the engine in core/ enforces the invariants and the
// server layer enforces who may ask.
package loto

import (
	"time"
)

// Mode is what a lock authorizes. See DESIGN.md §1: read is advisory
// and coexists with everything, write is exclusive against other
// writes, and write-exclusive takes and holds the machine alone.
type Mode string

const (
	ModeRead           Mode = "read"
	ModeWrite          Mode = "write"
	ModeWriteExclusive Mode = "write_exclusive"
)

// Valid reports whether m is one of the three modes.
func (m Mode) Valid() bool {
	switch m {
	case ModeRead, ModeWrite, ModeWriteExclusive:
		return true
	}
	return false
}

// IsWrite reports whether the mode consumes a scope's write budget.
// Write-exclusive is a write; read is not.
func (m Mode) IsWrite() bool {
	return m == ModeWrite || m == ModeWriteExclusive
}

// HolderKind distinguishes the two species of lock holder. The
// distinction is load-bearing: machine holders must carry a TTL, and
// only humans may force.
type HolderKind string

const (
	HolderHuman   HolderKind = "human"
	HolderMachine HolderKind = "machine"
)

// Labels is a machine's label set, the input to every selector in the
// system.
type Labels map[string]string

// Machine is a unit of access control.
type Machine struct {
	ID   uint   `gorm:"primaryKey"`
	Name string `gorm:"size:255;uniqueIndex;not null"`

	// Labels is serialized as JSON and evaluated by the selector
	// layer; changing it must rebuild scope membership.
	Labels Labels `gorm:"serializer:json;not null"`

	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Machine) TableName() string { return "machines" }

// SelectorRequirement is one expression in a selector, with
// Kubernetes semantics: In and NotIn test a key's value (NotIn is
// satisfied by an absent key), Exists and DoesNotExist test presence.
type SelectorRequirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values,omitempty"`
}

// Selector is a conjunction of label equalities and expressions. An
// empty selector matches every machine, which is why configuration
// guards refuse locks while any scope is empty rather than trusting
// selectors to be meaningful.
type Selector struct {
	MatchLabels      map[string]string     `json:"matchLabels,omitempty"`
	MatchExpressions []SelectorRequirement `json:"matchExpressions,omitempty"`
}

// SelectorList is the union of a scope's selectors: a machine is a
// member if any selector in the list matches it. There is no
// first-match ordering anywhere in loto.
type SelectorList []Selector

// LimitValue expresses a scope limit either as an absolute count or
// as a percentage of the scope's current machine population.
type LimitValue struct {
	// Percent selects the interpretation of Value: false is an
	// absolute count of concurrent locks, true is a percentage
	// (1-100) of the scope's membership.
	Percent bool `json:"percent"`
	Value   int  `json:"value"`
}

// Allowed reports how many concurrent locks the limit permits given a
// population. Percentages round down: "at most 10%" of 15 machines is
// 1, never 2.
func (l LimitValue) Allowed(population int) int {
	if l.Percent {
		return population * l.Value / 100
	}
	return l.Value
}

// Valid reports whether the limit is well-formed.
func (l LimitValue) Valid() bool {
	if l.Value < 0 {
		return false
	}
	if l.Percent && l.Value > 100 {
		return false
	}
	return true
}

// ClassLimit is a per-scope sub-limit on one work class, enforced
// inside the scope's total write budget. A class never exempts a lock
// from the total; it can only be stricter.
type ClassLimit struct {
	Class string     `json:"class"`
	Max   LimitValue `json:"max"`
}

// CheckerConfig references an external check attached to a scope.
// The checker is consulted on the acquisition path only: expiry and
// release never ask anyone anything. A scope whose checker is
// unreachable fails closed.
type CheckerConfig struct {
	// Name identifies the checker in audits and refusal reports.
	Name string `json:"name"`

	// URL is the webhook endpoint. The request carries the machine's
	// full label set, because that is how the checker decides which
	// checks apply to it.
	URL string `json:"url"`

	// TimeoutSeconds bounds one check; zero means the default.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// DefaultCheckTimeoutSeconds bounds a webhook check when the scope
// does not state one.
const DefaultCheckTimeoutSeconds = 5

// Scope is a named set of machines sharing a blast radius or a
// capacity, with the limits on how much work may be in flight across
// its membership. "Failure domain" and "resource pool" are the same
// thing; loto calls it a scope.
type Scope struct {
	ID   uint   `gorm:"primaryKey"`
	Name string `gorm:"size:255;uniqueIndex;not null"`

	// Selectors define membership over machine labels. Editing them
	// must rebuild this scope's membership.
	Selectors SelectorList `gorm:"serializer:json;not null"`

	// WriteLimit, ReadLimit, and ClassLimits bound in-flight locks.
	// A nil pointer means unbounded.
	WriteLimit  *LimitValue  `gorm:"serializer:json"`
	ReadLimit   *LimitValue  `gorm:"serializer:json"`
	ClassLimits []ClassLimit `gorm:"serializer:json"`

	// Checkers are external systems asked, on the acquisition path,
	// whether work on this scope's machines may proceed.
	Checkers []CheckerConfig `gorm:"serializer:json"`

	CreatedAt time.Time
	UpdatedAt time.Time
}

func (Scope) TableName() string { return "scopes" }

// ScopeMember is materialized scope membership: one row per
// (scope, machine) pair whose selector matches. It is rebuilt
// transactionally whenever a machine's labels or a scope's selectors
// change, so the lock path costs joins and counts, never a walk of
// the fleet.
type ScopeMember struct {
	ScopeID   uint `gorm:"primaryKey"`
	MachineID uint `gorm:"primaryKey;index"`
}

func (ScopeMember) TableName() string { return "scope_members" }

// WorkClass is a name in the global registry of kinds of impacting
// work. The registry only answers "does this class exist"; all policy
// about it lives in the scopes that reference it.
type WorkClass struct {
	ID          uint   `gorm:"primaryKey"`
	Name        string `gorm:"size:255;uniqueIndex;not null"`
	Description string `gorm:"size:1000"`
}

func (WorkClass) TableName() string { return "work_classes" }

// Lock is live state: the row exists if and only if the lock exists.
// Terminal transitions delete the row; history lives in LockEvent.
// There is deliberately no state column that could drift out of
// agreement with the row's existence.
type Lock struct {
	ID        uint `gorm:"primaryKey"`
	MachineID uint `gorm:"not null;index"`

	// Holder is the normalized identity that holds the lock. Which
	// machine was targeted is this row's MachineID; the holder is who
	// did the targeting.
	Holder     string     `gorm:"size:255;not null"`
	HolderKind HolderKind `gorm:"size:16;not null"`

	Mode      Mode   `gorm:"size:32;not null"`
	WorkClass string `gorm:"size:255"`
	Reason    string `gorm:"size:1000;not null"`

	AcquiredAt time.Time `gorm:"not null"`
	UpdatedAt  time.Time

	// ExpiresAt is nil for human locks, which live until released,
	// and required for machine locks, which die without renewal.
	// Held-ness is derived: a lock is held iff its row exists and
	// (ExpiresAt is nil or in the future).
	ExpiresAt *time.Time `gorm:"index"`
}

func (Lock) TableName() string { return "locks" }

// Held reports whether the lock is held at the given instant, given
// that its row still exists.
func (l Lock) Held(now time.Time) bool {
	return l.ExpiresAt == nil || l.ExpiresAt.After(now)
}

// Lock event actions.
const (
	EventAcquired       = "acquired"
	EventRenewed        = "renewed"
	EventReleased       = "released"
	EventExpired        = "expired"
	EventForceCancelled = "force_cancelled"
)

// LockEvent is the append-only record of every lock transition. It is
// the table that grows; retention is a horizon beyond which rows are
// deleted, and events are self-contained so archiving them elsewhere
// is a copy, not a translation.
type LockEvent struct {
	ID uint `gorm:"primaryKey"`

	// LockID correlates events about one lock. It is not a foreign
	// key: the lock row is deleted at terminal transitions and the
	// event outlives it.
	LockID    *uint `gorm:"index"`
	MachineID uint  `gorm:"not null;index:idx_events_machine_at"`

	Action string    `gorm:"size:32;not null"`
	Actor  string    `gorm:"size:255;not null"`
	At     time.Time `gorm:"not null;index:idx_events_machine_at"`

	// Detail carries JSON context: for force_cancelled, a snapshot of
	// the cancelled lock; for refusals at other layers, whatever the
	// writer needs to make the event self-explanatory.
	Detail string `gorm:"type:text"`
}

func (LockEvent) TableName() string { return "lock_events" }

// Models is the full schema in migration order: parents before
// children, because PostgreSQL validates foreign keys at DDL time.
var Models = []any{
	&Machine{},
	&Scope{},
	&ScopeMember{},
	&WorkClass{},
	&Lock{},
	&LockEvent{},
}
