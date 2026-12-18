// Package api holds the wire types shared by the server's JSON
// endpoints and the CLI client. They live in one package so the two
// sides cannot drift: a field renamed here is a field renamed in both
// handlers, and the compiler says so.
package api

import (
	"time"

	"github.com/the-maldridge/loto"
)

// Lock is the wire form of a held lock. The machine is named, not
// numbered: nobody debugging an incident wants to translate an ID.
type Lock struct {
	ID         uint            `json:"id"`
	Machine    string          `json:"machine"`
	Holder     string          `json:"holder"`
	HolderKind loto.HolderKind `json:"holder_kind"`
	Mode       loto.Mode       `json:"mode"`
	WorkClass  string          `json:"work_class,omitempty"`
	Reason     string          `json:"reason"`
	AcquiredAt time.Time       `json:"acquired_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
	ExpiresAt  *time.Time      `json:"expires_at,omitempty"`
}

// AcquireParams is one all-or-nothing lock request.
type AcquireParams struct {
	Machines []string  `json:"machines"`
	Mode     loto.Mode `json:"mode"`

	// WorkClass applies to write locks only.
	WorkClass string `json:"work_class,omitempty"`
	Reason    string `json:"reason"`

	// TTLSeconds is required for machine holders (token-authenticated
	// requests) and ignored for human ones, whose locks live until
	// released.
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`

	// Force cancels conflicting locks instead of refusing. Humans
	// only, and the server requires LOTO:FORCE on top of that.
	Force bool `json:"force,omitempty"`
}

// Refusal is one failed check in a refused acquisition. It mirrors
// core.Refusal on the wire without importing the engine: the client
// should not carry the lock engine to print a refusal.
type Refusal struct {
	Machine string `json:"machine,omitempty"`
	Scope   string `json:"scope,omitempty"`
	Reason  string `json:"reason"`

	// Permanent is set when waiting cannot cure the refusal.
	Permanent bool `json:"permanent,omitempty"`
}

// AcquireResponse reports what an acquisition created. On refusal the
// server answers 422 with Refusals and no locks.
type AcquireResponse struct {
	Locks     []Lock    `json:"locks"`
	Cancelled []Lock    `json:"cancelled,omitempty"`
	Refusals  []Refusal `json:"refusals,omitempty"`
}

// RenewParams extends a held lock. There is no grace window: a renew
// re-passes every rule, exactly like a fresh acquisition.
type RenewParams struct {
	TTLSeconds int64 `json:"ttl_seconds"`
}

// Event is one row of the audit trail.
type Event struct {
	ID      uint      `json:"id"`
	LockID  *uint     `json:"lock_id,omitempty"`
	Machine string    `json:"machine"`
	Action  string    `json:"action"`
	Actor   string    `json:"actor"`
	At      time.Time `json:"at"`
	Detail  string    `json:"detail,omitempty"`
}

// MachineParams is the config write form of a machine.
type MachineParams struct {
	Name   string      `json:"name"`
	Labels loto.Labels `json:"labels"`
}

// ScopeParams is the config write form of a scope.
type ScopeParams struct {
	Name        string               `json:"name"`
	Selectors   loto.SelectorList    `json:"selectors"`
	WriteLimit  *loto.LimitValue     `json:"write_limit,omitempty"`
	ReadLimit   *loto.LimitValue     `json:"read_limit,omitempty"`
	ClassLimits []loto.ClassLimit    `json:"class_limits,omitempty"`
	Checkers    []loto.CheckerConfig `json:"checkers,omitempty"`
}

// ClassParams is the config write form of a work class.
type ClassParams struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ImpactRequest asks what a proposed configuration change would do.
// At most one of Machine and Scope is set: a proposed machine carries
// new labels, a proposed scope carries new selectors and limits.
type ImpactRequest struct {
	Machine *MachineParams `json:"machine,omitempty"`
	Scope   *ScopeParams   `json:"scope,omitempty"`
}

// ScopeImpact is the verdict on one scope under a proposed change.
type ScopeImpact struct {
	Scope       string           `json:"scope"`
	Population  int              `json:"population"`
	HeldWrites  int64            `json:"held_writes"`
	HeldReads   int64            `json:"held_reads"`
	HeldByClass map[string]int64 `json:"held_by_class,omitempty"`
	WriteLimit  string           `json:"write_limit,omitempty"`
	ReadLimit   string           `json:"read_limit,omitempty"`
	Violations  []string         `json:"violations,omitempty"`
}

// ImpactReport is the plan-time answer: every scope the proposal
// touches, with its counts and the violations the proposal would
// create. It writes nothing; acquisition is still the only thing that
// changes state.
type ImpactReport struct {
	Scopes []ScopeImpact `json:"scopes"`
}

// ErrorEnvelope is the shape of every non-2xx JSON answer.
type ErrorEnvelope struct {
	Error string `json:"error"`
}
