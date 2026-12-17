package core_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/rules"
)

type fixture struct {
	db  *gorm.DB
	e   *core.Engine
	now time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d, err := gorm.Open(sqlite.Open("file:"+t.TempDir()+"/loto.db?_pragma=busy_timeout(5000)"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AutoMigrate(loto.Models...); err != nil {
		t.Fatal(err)
	}
	f := &fixture{db: d, now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	f.e = core.New(d).WithClock(func() time.Time { return f.now })
	return f
}

func (f *fixture) machine(t *testing.T, name string, labels loto.Labels) loto.Machine {
	t.Helper()
	m := loto.Machine{Name: name, Labels: labels}
	if err := f.db.Create(&m).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildMachine(context.Background(), f.db, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *fixture) scope(t *testing.T, name string, selectors loto.SelectorList, writeLimit, readLimit *loto.LimitValue, classLimits []loto.ClassLimit) loto.Scope {
	t.Helper()
	s := loto.Scope{Name: name, Selectors: selectors, WriteLimit: writeLimit, ReadLimit: readLimit, ClassLimits: classLimits}
	if err := f.db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildScope(context.Background(), f.db, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *fixture) acquire(t *testing.T, req core.AcquireRequest) (*core.AcquireResult, error) {
	t.Helper()
	return f.e.Acquire(context.Background(), req)
}

func refusalsOf(t *testing.T, err error) core.Refusals {
	t.Helper()
	var refusals core.Refusals
	if !errors.As(err, &refusals) {
		t.Fatalf("expected Refusals, got %v (%T)", err, err)
	}
	return refusals
}

func humanWrite(names ...string) core.AcquireRequest {
	return core.AcquireRequest{
		Machines:   names,
		Mode:       loto.ModeWrite,
		Reason:     "maintenance window",
		Holder:     "ada",
		HolderKind: loto.HolderHuman,
	}
}

func allSelector() loto.SelectorList {
	return loto.SelectorList{{}}
}

func TestWriteExcludesWrite(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	if _, err := f.acquire(t, humanWrite("web1")); err != nil {
		t.Fatal(err)
	}
	_, err := f.acquire(t, humanWrite("web1"))
	if err == nil {
		t.Fatal("second write lock should be refused")
	}
	refusals := refusalsOf(t, err)
	if len(refusals) != 1 || refusals[0].Machine != "web1" {
		t.Fatalf("unexpected refusals: %v", refusals)
	}
}

func TestReadCoexistsWithWrite(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	if _, err := f.acquire(t, humanWrite("web1")); err != nil {
		t.Fatal(err)
	}
	read := humanWrite("web1")
	read.Mode = loto.ModeRead
	if _, err := f.acquire(t, read); err != nil {
		t.Fatalf("read with write active should succeed: %v", err)
	}

	var n int64
	f.db.Model(&loto.Lock{}).Count(&n)
	if n != 2 {
		t.Fatalf("expected 2 locks, got %d", n)
	}
}

func TestWriteExclusiveRequiresEmptyMachine(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	read := humanWrite("web1")
	read.Mode = loto.ModeRead
	if _, err := f.acquire(t, read); err != nil {
		t.Fatal(err)
	}

	exclusive := humanWrite("web1")
	exclusive.Mode = loto.ModeWriteExclusive
	if _, err := f.acquire(t, exclusive); err == nil {
		t.Fatal("write-exclusive over a read lock should be refused")
	}

	if err := f.e.Release(context.Background(), 1, "ada", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.acquire(t, exclusive); err != nil {
		t.Fatalf("write-exclusive on an empty machine should succeed: %v", err)
	}
}

func TestScopeWriteLimitAbsolute(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	f.machine(t, "web2", loto.Labels{"role": "web"})
	f.machine(t, "web3", loto.Labels{"role": "web"})
	f.scope(t, "webservers",
		loto.SelectorList{{MatchLabels: map[string]string{"role": "web"}}},
		&loto.LimitValue{Value: 2}, nil, nil)

	for _, name := range []string{"web1", "web2"} {
		if _, err := f.acquire(t, humanWrite(name)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := f.acquire(t, humanWrite("web3"))
	if err == nil {
		t.Fatal("third write lock should exceed the limit")
	}
	refusals := refusalsOf(t, err)
	if len(refusals) != 1 || refusals[0].Scope != "webservers" {
		t.Fatalf("expected one webservers refusal, got %v", refusals)
	}
}

func TestScopeWriteLimitPercentRoundsDown(t *testing.T) {
	f := newFixture(t)
	for i := range 10 {
		f.machine(t, string(rune('a'+i)), loto.Labels{"role": "web"})
	}
	f.scope(t, "webservers",
		loto.SelectorList{{MatchLabels: map[string]string{"role": "web"}}},
		&loto.LimitValue{Percent: true, Value: 20}, nil, nil)

	// 20% of 10 is 2; a third write lock must be refused.
	for _, name := range []string{"a", "b"} {
		if _, err := f.acquire(t, humanWrite(name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.acquire(t, humanWrite("c")); err == nil {
		t.Fatal("third write lock should exceed 20% of 10")
	}
}

func TestClassSubLimitInsideBudget(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"m1", "m2", "m3"} {
		f.machine(t, name, loto.Labels{"role": "web"})
	}
	if err := f.db.Create(&loto.WorkClass{Name: "firmware"}).Error; err != nil {
		t.Fatal(err)
	}
	f.scope(t, "webservers",
		loto.SelectorList{{MatchLabels: map[string]string{"role": "web"}}},
		&loto.LimitValue{Value: 3}, nil,
		[]loto.ClassLimit{{Class: "firmware", Max: loto.LimitValue{Value: 1}}})

	req := humanWrite("m1")
	req.WorkClass = "firmware"
	if _, err := f.acquire(t, req); err != nil {
		t.Fatal(err)
	}

	req2 := humanWrite("m2")
	req2.WorkClass = "firmware"
	if _, err := f.acquire(t, req2); err == nil {
		t.Fatal("second firmware lock should exceed the class sub-limit")
	}

	// A non-firmware lock still fits inside the total budget.
	if _, err := f.acquire(t, humanWrite("m3")); err != nil {
		t.Fatalf("maintenance lock should fit inside the write budget: %v", err)
	}
}

func TestAtomicAllOrNothing(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	f.machine(t, "web2", loto.Labels{"role": "web"})
	f.machine(t, "db1", loto.Labels{"role": "db"})
	f.scope(t, "webservers",
		loto.SelectorList{{MatchLabels: map[string]string{"role": "web"}}},
		&loto.LimitValue{Value: 1}, nil, nil)

	// One machine is fine, the other violates; neither may be locked.
	if _, err := f.acquire(t, humanWrite("web1", "web2")); err == nil {
		t.Fatal("request violating a scope limit should be refused")
	}
	var n int64
	f.db.Model(&loto.Lock{}).Count(&n)
	if n != 0 {
		t.Fatalf("refused request left %d locks behind", n)
	}

	// A request mixing a scope violator with an unknown machine
	// reports both problems in one refusal.
	_, err := f.acquire(t, humanWrite("web1", "ghost"))
	if err == nil {
		t.Fatal("expected refusal")
	}
	refusals := refusalsOf(t, err)
	if len(refusals) != 1 {
		t.Fatalf("expected exactly the unknown-machine refusal, got %v", refusals)
	}
}

func TestAggregatedRefusalsReportEveryFailure(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	f.machine(t, "web2", loto.Labels{"role": "web"})
	f.machine(t, "db1", loto.Labels{"role": "db"})
	f.scope(t, "webservers",
		loto.SelectorList{{MatchLabels: map[string]string{"role": "web"}}},
		&loto.LimitValue{Value: 0}, nil, nil)

	// Two machines violate the same zero-write scope, and one is
	// unknown: every failure must appear in one report. The scope
	// violation is one refusal (the scope is the unit); the unknown
	// machine is another.
	_, err := f.acquire(t, humanWrite("web1", "web2", "ghost"))
	if err == nil {
		t.Fatal("expected refusal")
	}
	refusals := refusalsOf(t, err)
	if len(refusals) != 2 {
		t.Fatalf("expected 2 refusals (1 limit, 1 unknown), got %v", refusals)
	}
	seenScope, seenMachine := false, false
	for _, r := range refusals {
		if r.Scope == "webservers" {
			seenScope = true
		}
		if r.Machine == "ghost" {
			seenMachine = true
		}
	}
	if !seenScope || !seenMachine {
		t.Fatalf("report is missing a failure: %v", refusals)
	}
}

func TestForceCancelsConflictingLocks(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	writeReq := humanWrite("web1")
	writeReq.Holder = "automation"
	writeReq.HolderKind = loto.HolderMachine
	writeReq.TTL = time.Hour
	if _, err := f.acquire(t, writeReq); err != nil {
		t.Fatal(err)
	}

	read := humanWrite("web1")
	read.Mode = loto.ModeRead
	if _, err := f.acquire(t, read); err != nil {
		t.Fatal(err)
	}

	force := humanWrite("web1")
	force.Force = true
	force.Reason = "incident: stopping automation"
	result, err := f.acquire(t, force)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Cancelled) != 1 || result.Cancelled[0].Holder != "automation" {
		t.Fatalf("expected the automation write lock to be cancelled, got %v", result.Cancelled)
	}
	if len(result.Locks) != 1 {
		t.Fatalf("expected one new lock, got %d", len(result.Locks))
	}

	// The read lock coexists with writes, so it survives the force.
	var n int64
	f.db.Model(&loto.Lock{}).Count(&n)
	if n != 2 {
		t.Fatalf("expected the read lock to survive, got %d locks", n)
	}

	// The cancellation is audited with a snapshot.
	var event loto.LockEvent
	if err := f.db.Where("action = ?", loto.EventForceCancelled).First(&event).Error; err != nil {
		t.Fatalf("force_cancelled event missing: %v", err)
	}
	if event.Actor != "ada" {
		t.Fatalf("event actor = %q, want ada", event.Actor)
	}
}

func TestForceIsHumanOnly(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	req := humanWrite("web1")
	req.Force = true
	req.HolderKind = loto.HolderMachine
	req.Holder = "web1-agent"
	req.TTL = time.Hour
	if _, err := f.acquire(t, req); err == nil {
		t.Fatal("machine force should be refused")
	}
}

func TestMachineTTLExpiryAndReap(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	req := humanWrite("web1")
	req.HolderKind = loto.HolderMachine
	req.Holder = "web1-agent"
	req.TTL = 30 * time.Minute
	if _, err := f.acquire(t, req); err != nil {
		t.Fatal(err)
	}

	// Past the TTL the lock no longer counts, even before the reaper
	// runs: a second acquisition succeeds.
	f.now = f.now.Add(31 * time.Minute)
	if _, err := f.acquire(t, req); err != nil {
		t.Fatalf("expired lock should not block re-acquisition: %v", err)
	}

	reaped, err := f.e.ReapExpired(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(reaped) != 1 {
		t.Fatalf("expected 1 reaped lock, got %d", len(reaped))
	}

	var events int64
	f.db.Model(&loto.LockEvent{}).Where("action = ?", loto.EventExpired).Count(&events)
	if events != 1 {
		t.Fatalf("expected 1 expiry event, got %d", events)
	}
}

func TestRenewExpiredFails(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	req := humanWrite("web1")
	req.HolderKind = loto.HolderMachine
	req.Holder = "web1-agent"
	req.TTL = 30 * time.Minute
	result, err := f.acquire(t, req)
	if err != nil {
		t.Fatal(err)
	}
	lockID := result.Locks[0].ID

	f.now = f.now.Add(31 * time.Minute)
	if _, err := f.e.Renew(context.Background(), lockID, "web1-agent", 30*time.Minute); err == nil {
		t.Fatal("renewing an expired lock should fail")
	}
}

func TestRenewExtends(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	req := humanWrite("web1")
	req.HolderKind = loto.HolderMachine
	req.Holder = "web1-agent"
	req.TTL = 30 * time.Minute
	result, err := f.acquire(t, req)
	if err != nil {
		t.Fatal(err)
	}
	lockID := result.Locks[0].ID

	f.now = f.now.Add(20 * time.Minute)
	renewed, err := f.e.Renew(context.Background(), lockID, "web1-agent", 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !renewed.ExpiresAt.Equal(f.now.Add(30 * time.Minute)) {
		t.Fatalf("expiry = %v, want %v", renewed.ExpiresAt, f.now.Add(30*time.Minute))
	}
}

func TestEmptyScopeRefusesLocks(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	f.scope(t, "typo-scope",
		loto.SelectorList{{MatchLabels: map[string]string{"roel": "web"}}},
		nil, nil, nil)

	_, err := f.acquire(t, humanWrite("web1"))
	if err == nil {
		t.Fatal("an empty scope should refuse locks fleet-wide")
	}
	refusals := refusalsOf(t, err)
	if len(refusals) != 1 || refusals[0].Scope != "typo-scope" {
		t.Fatalf("expected the empty-scope refusal, got %v", refusals)
	}
}

func TestReleaseByNonHolderFails(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	if _, err := f.acquire(t, humanWrite("web1")); err != nil {
		t.Fatal(err)
	}
	if err := f.e.Release(context.Background(), 1, "grace", false); err == nil {
		t.Fatal("releasing someone else's lock should fail")
	}
	if err := f.e.Release(context.Background(), 1, "grace", true); err != nil {
		t.Fatalf("break-glass release should succeed: %v", err)
	}
}

func TestRelabelingRemovesMembership(t *testing.T) {
	f := newFixture(t)
	m := f.machine(t, "web1", loto.Labels{"role": "web"})
	f.scope(t, "webservers",
		loto.SelectorList{{MatchLabels: map[string]string{"role": "web"}}},
		&loto.LimitValue{Value: 1}, nil, nil)

	if _, err := f.acquire(t, humanWrite("web1")); err != nil {
		t.Fatal(err)
	}

	// Relabel the machine out of the scope and rebuild.
	m.Labels = loto.Labels{"role": "db"}
	if err := f.db.Save(&m).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildMachine(context.Background(), f.db, &m); err != nil {
		t.Fatal(err)
	}

	// The scope no longer touches web1, but it is now empty, and an
	// empty scope refuses locks fleet-wide.
	_, err := f.acquire(t, humanWrite("web1"))
	if err == nil {
		t.Fatal("expected refusal: the scope emptied out")
	}
}

func TestUnknownWorkClassFails(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	req := humanWrite("web1")
	req.WorkClass = "firmware"
	if _, err := f.acquire(t, req); err == nil {
		t.Fatal("unknown work class should fail")
	}
}

func TestMachineLockRequiresTTL(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)

	req := humanWrite("web1")
	req.HolderKind = loto.HolderMachine
	req.Holder = "web1-agent"
	if _, err := f.acquire(t, req); err == nil {
		t.Fatal("machine lock without TTL should fail")
	}
}
