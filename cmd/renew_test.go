package cmd

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/db"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/server"
)

// A caller that never saw the lock's ID extends it by machine and
// reason, and only that lock moves. A lock that is gone is an error.
func TestRenewByMachineAndReason(t *testing.T) {
	a := webapptest.NewApp(t, webapp.WithDBOptions(db.WithAutoMigrate(loto.Models...)))
	a.InstallAuth()
	e := core.New(a.DB.Raw())
	server.Register(a.App, e)
	a.Account("bot", "correct-horse-battery-staple", "LOTO:LOCK")
	token, err := a.AuthService().NewToken(t.Context(), "bot", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DB.Create(&loto.Machine{Name: "web1"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"patching", "backup"} {
		_, err := e.Acquire(context.Background(), core.AcquireRequest{
			Machines: []string{"web1"}, Mode: loto.ModeRead, Reason: reason,
			Holder: "bot", HolderKind: loto.HolderMachine, TTL: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	url := a.Serve()
	run := func(args ...string) error {
		flagUser, flagToken, flagPWFile = "", "", ""
		renewMachine, renewReason, renewTTL = "", "", time.Hour
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs(append(args, "--server", url, "--token", token.Token))
		return rootCmd.Execute()
	}

	if err := run("renew", "--machine", "web1", "--reason", "patching", "--ttl", "3h"); err != nil {
		t.Fatal(err)
	}
	var locks []loto.Lock
	if err := a.DB.Raw().Order("id").Find(&locks).Error; err != nil {
		t.Fatal(err)
	}
	if len(locks) != 2 {
		t.Fatalf("locks = %+v", locks)
	}
	long := func(l loto.Lock) bool { return l.ExpiresAt != nil && time.Until(*l.ExpiresAt) > 2*time.Hour }
	if !long(locks[0]) || long(locks[1]) {
		t.Errorf("only the patching lock should have moved: %+v", locks)
	}

	for name, args := range map[string][]string{
		"no such reason":         {"renew", "--machine", "web1", "--reason", "nothing like it"},
		"machine without reason": {"renew", "--machine", "web1"},
		"reason without machine": {"renew", "--reason", "patching"},
		"both an ID and machine": {"renew", "1", "--machine", "web1", "--reason", "patching"},
		"nothing named":          {"renew"},
	} {
		if err := run(args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
