package core_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/internal/pgtest"
)

const (
	rounds = 20
	racers = 8
)

// pgFixture is a fixture over PostgreSQL, where concurrent
// transactions really do run concurrently.
func pgFixture(t *testing.T) *fixture {
	t.Helper()
	d := pgtest.Open(t, pgtest.DSN(t))
	if err := d.AutoMigrate(loto.Models...); err != nil {
		t.Fatal(err)
	}
	return &fixture{db: d, e: core.New(d)}
}

// race runs fn in every racer at once and counts the successes.
func race(fn func(i int) error) int {
	var wg sync.WaitGroup
	var won atomic.Int32
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if fn(i) == nil {
				won.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	return int(won.Load())
}

func (f *fixture) count(t *testing.T, model any, where ...any) int64 {
	t.Helper()
	var n int64
	q := f.db.Model(model)
	if len(where) > 0 {
		q = q.Where(where[0], where[1:]...)
	}
	if err := q.Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *fixture) clear(t *testing.T) {
	t.Helper()
	for _, q := range []string{"DELETE FROM locks", "DELETE FROM lock_events"} {
		if err := f.db.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPostgresConcurrentWritesExclude(t *testing.T) {
	f := pgFixture(t)
	f.machine(t, "web1", nil)
	for _, mode := range []loto.Mode{loto.ModeWrite, loto.ModeWriteExclusive} {
		for range rounds {
			f.clear(t)
			won := race(func(int) error {
				req := humanWrite("web1")
				req.Mode = mode
				_, err := f.e.Acquire(context.Background(), req)
				return err
			})
			if won != 1 {
				t.Fatalf("%s: %d of %d concurrent acquisitions succeeded, want 1", mode, won, racers)
			}
		}
	}
}

func TestPostgresConcurrentAcquireHonorsScopeLimit(t *testing.T) {
	f := pgFixture(t)
	for i := range racers {
		f.machine(t, fmt.Sprintf("web%d", i), nil)
	}
	f.scope(t, "all", allSelector(), &loto.LimitValue{Value: 2}, nil, nil)
	for range rounds {
		f.clear(t)
		won := race(func(i int) error {
			_, err := f.e.Acquire(context.Background(), humanWrite(fmt.Sprintf("web%d", i)))
			return err
		})
		if won != 2 {
			t.Fatalf("%d concurrent acquisitions succeeded under a write limit of 2", won)
		}
	}
}

// Overlapping multi-machine requests must queue, not deadlock.
func TestPostgresOverlappingRequestsDoNotDeadlock(t *testing.T) {
	f := pgFixture(t)
	for i := range racers {
		f.machine(t, fmt.Sprintf("web%d", i), nil)
	}
	f.scope(t, "all", allSelector(), nil, nil, nil)
	f.scope(t, "also", allSelector(), nil, nil, nil)
	for range rounds {
		f.clear(t)
		won := race(func(i int) error {
			req := humanWrite(fmt.Sprintf("web%d", i), fmt.Sprintf("web%d", (i+1)%racers))
			req.Mode = loto.ModeRead
			_, err := f.e.Acquire(context.Background(), req)
			if err != nil {
				t.Log(err)
			}
			return err
		})
		if won != racers {
			t.Fatalf("%d of %d read acquisitions succeeded", won, racers)
		}
	}
}

// A lock is released once, however many callers try.
func TestPostgresConcurrentReleaseAndReap(t *testing.T) {
	f := pgFixture(t)
	f.machine(t, "web1", nil)
	for range rounds {
		f.clear(t)
		res, err := f.acquire(t, humanWrite("web1"))
		if err != nil {
			t.Fatal(err)
		}
		race(func(int) error {
			return f.e.Release(context.Background(), res.Locks[0].ID, "ada", false)
		})
		if n := f.count(t, &loto.LockEvent{}, "action = ?", loto.EventReleased); n != 1 {
			t.Fatalf("%d release events for one lock", n)
		}

		f.clear(t)
		req := rebootLock("a")
		req.TTL = time.Millisecond
		if _, err := f.acquire(t, req); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		race(func(int) error {
			_, err := f.e.ReapExpired(context.Background())
			return err
		})
		if n := f.count(t, &loto.LockEvent{}, "action = ?", loto.EventExpired); n != 1 {
			t.Fatalf("%d expiry events for one lock", n)
		}
	}
}

// A renewal racing the expiry of its own lock must never leave two
// holders of an exclusive machine.
func TestPostgresRenewRacingAcquire(t *testing.T) {
	f := pgFixture(t)
	f.machine(t, "web1", nil)
	for n := range 200 {
		f.clear(t)
		req := rebootLock("a")
		req.TTL = 20 * time.Millisecond
		res, err := f.acquire(t, req)
		if err != nil {
			t.Fatal(err)
		}
		// Sweep the start time across the instant of expiry.
		time.Sleep(15*time.Millisecond + time.Duration(n%50)*200*time.Microsecond)
		race(func(i int) error {
			if i%2 == 0 {
				_, err := f.e.Renew(context.Background(), res.Locks[0].ID, "a", time.Hour)
				return err
			}
			_, err := f.acquire(t, rebootLock("b"))
			return err
		})
		if live := f.count(t, &loto.Lock{}, "expires_at > ?", time.Now().UTC()); live > 1 {
			t.Fatalf("round %d: %d live write-exclusive locks on one machine", n, live)
		}
	}
}
