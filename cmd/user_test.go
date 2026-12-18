package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/db"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/server"
)

// A person signs in with --user and holds locks as a human: no TTL is
// needed, and the lock is theirs to release.
func TestHumanLoginHoldsHumanLocks(t *testing.T) {
	a := webapptest.NewApp(t, webapp.WithDBOptions(db.WithAutoMigrate(loto.Models...)))
	a.InstallAuth()
	server.Register(a.App, core.New(a.DB.Raw()))
	const pw = "correct-horse-battery-staple"
	a.Account("alice", pw, "LOTO:LOCK")
	if err := a.DB.Create(&loto.Machine{Name: "web1"}).Error; err != nil {
		t.Fatal(err)
	}
	url := a.Serve()

	pwfile := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pwfile, []byte(pw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(env map[string]string, args ...string) error {
		flagUser, flagToken, flagPWFile, flagCert, flagKey, flagCA = "", "", "", "", "", ""
		unlockMachine, unlockReason, unlockAny = "", "", false
		lockMode, lockClass, lockReason, lockTTL, lockForce = "write", "", "", 0, false
		t.Setenv("LOTO_PASSWORD", "")
		for k, v := range env {
			t.Setenv(k, v)
		}
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		rootCmd.SetArgs(args)
		return rootCmd.Execute()
	}

	// The password from a file, with no TTL.
	if err := run(nil, "lock", "web1", "--reason", "patching", "--server", url,
		"--user", "alice", "--password-file", pwfile); err != nil {
		t.Fatalf("lock: %v", err)
	}
	var held []loto.Lock
	if err := a.DB.Raw().Find(&held).Error; err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held[0].Holder != "alice" || held[0].HolderKind != loto.HolderHuman {
		t.Fatalf("locks = %+v, want one human lock held by alice", held)
	}

	// The password from the environment, releasing by machine and reason.
	if err := run(map[string]string{"LOTO_PASSWORD": pw},
		"unlock", "--machine", "web1", "--reason", "patching", "--server", url, "--user", "alice"); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if err := a.DB.Raw().Find(&held).Error; err != nil || len(held) != 0 {
		t.Fatalf("locks left: %+v, %v", held, err)
	}

	for name, c := range map[string]struct {
		env  map[string]string
		args []string
	}{
		"wrong password": {map[string]string{"LOTO_PASSWORD": "nope"},
			[]string{"status", "--server", url, "--user", "alice"}},
		"unknown user": {map[string]string{"LOTO_PASSWORD": pw},
			[]string{"status", "--server", url, "--user", "mallory"}},
		"user and token": {map[string]string{"LOTO_PASSWORD": pw},
			[]string{"status", "--server", url, "--user", "alice", "--token", "x"}},
		"user and certificate": {map[string]string{"LOTO_PASSWORD": pw},
			[]string{"status", "--server", url, "--user", "alice", "--cert", "c.pem", "--key", "k.pem"}},
		"missing password file": {nil,
			[]string{"status", "--server", url, "--user", "alice", "--password-file", filepath.Join(t.TempDir(), "absent")}},
	} {
		if err := run(c.env, c.args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
