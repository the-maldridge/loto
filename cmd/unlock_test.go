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

// A caller that never saw the lock's ID releases it by machine and
// reason, and nothing else goes with it.
func TestUnlockByMachineAndReason(t *testing.T) {
	a := webapptest.NewApp(t, webapp.WithDBOptions(db.WithAutoMigrate(loto.Models...)))
	a.InstallAuth()
	e := core.New(a.DB.Raw())
	server.Register(a.App, e)
	a.Account("bot", "correct-horse-battery-staple", "LOTO:LOCK")
	token, err := a.AuthService().NewToken(t.Context(), "bot", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"web1", "web2"} {
		if err := a.DB.Create(&loto.Machine{Name: name}).Error; err != nil {
			t.Fatal(err)
		}
	}
	lock := func(machine, reason string) {
		t.Helper()
		_, err := e.Acquire(context.Background(), core.AcquireRequest{
			Machines: []string{machine}, Mode: loto.ModeRead, Reason: reason,
			Holder: "bot", HolderKind: loto.HolderMachine, TTL: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	lock("web1", "reboot: now")
	lock("web1", "backup")
	lock("web2", "reboot: now")

	url := a.Serve()
	run := func(args ...string) error {
		unlockMachine, unlockReason, unlockAny = "", "", false
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs(append(args, "--server", url, "--token", token.Token))
		return rootCmd.Execute()
	}

	for range 2 { // the second time there is nothing left to do
		if err := run("unlock", "--machine", "web1", "--reason", "reboot: now"); err != nil {
			t.Fatal(err)
		}
	}
	var left []loto.Lock
	if err := a.DB.Raw().Order("id").Find(&left).Error; err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0].Reason != "backup" || left[1].Reason != "reboot: now" {
		t.Errorf("locks left: %+v", left)
	}

	for name, args := range map[string][]string{
		"machine without reason": {"unlock", "--machine", "web1"},
		"reason without machine": {"unlock", "--reason", "backup"},
		"both an ID and machine": {"unlock", "1", "--machine", "web1", "--reason", "backup"},
		"nothing named":          {"unlock"},
		"any with machine":       {"unlock", "--any", "--machine", "web1", "--reason", "backup"},
	} {
		if err := run(args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
