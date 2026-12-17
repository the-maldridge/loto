package server

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/db"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/internal/pgtest"
)

func pgApp(t *testing.T) *webapptest.App {
	t.Helper()
	dsn := pgtest.DSN(t)
	return webapptest.NewApp(t, webapp.WithDBOptions(
		db.WithDriver(db.DriverPostgres),
		db.WithDSN(dsn),
		db.WithAutoMigrate(loto.Models...),
	))
}

// Membership is a cache of labels and selectors, so concurrent
// configuration writes must not leave it stale.
func TestPostgresConcurrentConfigKeepsMembership(t *testing.T) {
	a := pgApp(t)
	ctx := context.Background()
	const n = 8
	for i := range n {
		if err := saveMachine(a.App, ctx, fmt.Sprint("m", i), loto.Labels{}, true); err != nil {
			t.Fatal(err)
		}
	}
	scope := api.ScopeParams{Name: "s", Selectors: loto.SelectorList{{MatchLabels: map[string]string{"in": "yes"}}}}
	if err := saveScope(a.App, ctx, scope, true); err != nil {
		t.Fatal(err)
	}
	for round := range 30 {
		want := []string{"yes", "no"}[round%2]
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := saveMachine(a.App, ctx, fmt.Sprint("m", i), loto.Labels{"in": want}, false); err != nil {
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()
		var members int64
		a.DB.Raw().Model(&loto.ScopeMember{}).Count(&members)
		expect := int64(0)
		if want == "yes" {
			expect = n
		}
		if t.Failed() || members != expect {
			t.Fatalf("round %d: %d members, want %d", round, members, expect)
		}
	}
}

// Deleting a machine while it is being locked must not leave a lock on
// a machine that no longer exists.
func TestPostgresDeleteRacingAcquire(t *testing.T) {
	a := pgApp(t)
	ctx := context.Background()
	e := core.New(a.DB.Raw())
	for round := range 40 {
		name := fmt.Sprint("m", round)
		if err := saveMachine(a.App, ctx, name, loto.Labels{}, true); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		var lockErr, deleteErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, lockErr = e.Acquire(ctx, core.AcquireRequest{
				Machines: []string{name}, Mode: loto.ModeWrite, Reason: "x",
				Holder: "ada", HolderKind: loto.HolderHuman,
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			deleteErr = deleteMachineRow(a.App, name)
		}()
		close(start)
		wg.Wait()
		if (lockErr == nil) == (deleteErr == nil) {
			t.Fatalf("round %d: exactly one should succeed: lock=%v delete=%v", round, lockErr, deleteErr)
		}
	}
}
