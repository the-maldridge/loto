package cmd

import (
	"context"
	"errors"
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

// A caller that retries has to tell a busy fleet from a request that can
// never succeed from a server it cannot reach, by status alone.
func TestExitCodes(t *testing.T) {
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
	if _, err := e.Acquire(context.Background(), core.AcquireRequest{
		Machines: []string{"web1"}, Mode: loto.ModeWriteExclusive, Reason: "someone else",
		Holder: "other", HolderKind: loto.HolderMachine, TTL: time.Hour,
	}); err != nil {
		t.Fatal(err)
	}

	url := a.Serve()
	run := func(server string, args ...string) error {
		flagUser, flagToken, flagPWFile = "", "", ""
		lockMode, lockClass, lockReason, lockTTL, lockForce = "write", "", "", 0, false
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs(append(args, "--server", server, "--token", token.Token))
		return rootCmd.Execute()
	}

	for name, c := range map[string]struct {
		server string
		args   []string
		want   int
	}{
		"granted":                {url, []string{"lock", "web1", "--mode", "read", "--reason", "x", "--ttl", "1m"}, 0},
		"busy: held by another":  {url, []string{"lock", "web1", "--reason", "x", "--ttl", "1m"}, exitRefused},
		"never: unknown machine": {url, []string{"lock", "ghost", "--reason", "x", "--ttl", "1m"}, exitImpossible},
		"unreachable":            {"http://127.0.0.1:1", []string{"lock", "web1", "--reason", "x", "--ttl", "1m"}, exitFailure},
	} {
		// the first case needs the other holder gone to be granted
		if name == "granted" {
			a.DB.Raw().Where("holder = ?", "other").Delete(&loto.Lock{})
		}
		err := run(c.server, c.args...)
		if got := ExitCode(err); got != c.want {
			t.Errorf("%s: exit %d (%v), want %d", name, got, err, c.want)
		}
		if name == "granted" {
			a.DB.Raw().Where("holder = ?", "bot").Delete(&loto.Lock{})
			if _, err := e.Acquire(context.Background(), core.AcquireRequest{
				Machines: []string{"web1"}, Mode: loto.ModeWriteExclusive, Reason: "someone else",
				Holder: "other", HolderKind: loto.HolderMachine, TTL: time.Hour,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ExitCode(nil) != 0 || ExitCode(errors.New("x")) != exitFailure {
		t.Error("nil is 0 and any other error is 1")
	}
}
