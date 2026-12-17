package core_test

import (
	"context"
	"testing"
	"time"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
)

func rebootLock(holder string) core.AcquireRequest {
	return core.AcquireRequest{
		Machines:   []string{"web1"},
		Mode:       loto.ModeWriteExclusive,
		Reason:     "reboot",
		Holder:     holder,
		HolderKind: loto.HolderMachine,
		TTL:        30 * time.Minute,
	}
}

func newYork(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	return loc
}

// SQLite compares times as text, so a TTL that spans a change of UTC
// offset must not free the lock early.
func TestTTLHoldsAcrossDSTChange(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", nil)
	// 01:50 EDT, ten minutes before the clocks fall back.
	f.now = time.Date(2026, 11, 1, 5, 50, 0, 0, time.UTC).In(newYork(t))

	res, err := f.acquire(t, rebootLock("a"))
	if err != nil {
		t.Fatal(err)
	}

	f.now = f.now.Add(5 * time.Minute)
	if _, err := f.acquire(t, rebootLock("b")); err == nil {
		t.Fatal("a second write-exclusive lock was taken 5m into a 30m TTL")
	}
	reaped, err := f.e.ReapExpired(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(reaped) != 0 {
		t.Fatalf("reaper removed a live lock: %+v", reaped)
	}
	if _, err := f.e.Renew(context.Background(), res.Locks[0].ID, "a", 30*time.Minute); err != nil {
		t.Fatalf("renewing a live lock: %v", err)
	}
}

// Rows written before times were stored in UTC carry a local offset,
// and must keep their meaning once comparisons are made in UTC.
func TestNormalizeTimesKeepsOldLocksHeld(t *testing.T) {
	f := newFixture(t)
	m := f.machine(t, "web1", nil)
	west := time.FixedZone("west", -6*60*60)
	exp := f.now.Add(30 * time.Minute).In(west)
	old := loto.Lock{
		MachineID: m.ID, Holder: "a", HolderKind: loto.HolderMachine,
		Mode: loto.ModeWriteExclusive, Reason: "reboot",
		AcquiredAt: f.now.In(west), ExpiresAt: &exp,
	}
	if err := f.db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}

	if err := f.e.NormalizeTimes(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, err := f.acquire(t, rebootLock("b")); err == nil {
		t.Fatal("a lock stored with a local offset was treated as expired")
	}
}
