package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/db"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/rules"
)

// The HTML UI tests build the same application server.New builds — the
// Bulma theme, the embedded templates, authentication, and the registered
// API and UI — minus the bootstrap account, so what is under test is the
// wiring a person meets in a browser, not a stub of it.

const uiTestPassword = "correct-horse-battery-staple"

func newUIApp(t *testing.T, opts ...auth.Option) *webapptest.App {
	t.Helper()
	a := webapptest.NewApp(t,
		webapp.WithDBOptions(db.WithAutoMigrate(loto.Models...)),
		webapp.WithTheme("bulma"),
		webapp.WithTemplates("loto", templateFS),
	)
	a.InstallAuth(opts...)
	e := core.New(a.DB.Raw())
	Register(a.App, e)
	registerUI(a.App, e)
	return a
}

func seedUIMachine(t *testing.T, a *webapptest.App, name string, labels loto.Labels) {
	t.Helper()
	m := loto.Machine{Name: name, Labels: labels}
	if err := a.DB.Create(&m).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildMachine(context.Background(), a.DB.Raw(), &m); err != nil {
		t.Fatal(err)
	}
}

// uiSignIn signs in and then makes one safe request, which re-issues the
// CSRF cookie bound to the new identity: the token issued before login
// belongs to nobody, and a form submitted with it would be refused.
func uiSignIn(t *testing.T, a *webapptest.App, identity string) {
	t.Helper()
	a.SignIn(identity)
	a.Get("/locks")
}

// acquireLock drives the engine directly to place a held lock, which is
// the state the board and the release flow are about.
func acquireLock(t *testing.T, a *webapptest.App, machine, holder string) {
	t.Helper()
	e := core.New(a.DB.Raw())
	if _, err := e.Acquire(context.Background(), core.AcquireRequest{
		Machines:   []string{machine},
		Mode:       loto.ModeWrite,
		Reason:     "seeded for the UI test",
		Holder:     holder,
		HolderKind: loto.HolderHuman,
	}); err != nil {
		t.Fatal(err)
	}
}

// acquireLockWithClass places a held write lock that carries a work class,
// for the config flows where a class is referenced by held work.
func acquireLockWithClass(t *testing.T, a *webapptest.App, class, holder string) {
	t.Helper()
	e := core.New(a.DB.Raw())
	if _, err := e.Acquire(context.Background(), core.AcquireRequest{
		Machines:   []string{"pump-1"},
		Mode:       loto.ModeWrite,
		WorkClass:  class,
		Reason:     "seeded for the UI test",
		Holder:     holder,
		HolderKind: loto.HolderHuman,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestUIHomeRedirectsAnonymous(t *testing.T) {
	a := newUIApp(t)
	resp := a.Get("/")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("home: got %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/login" {
		t.Errorf("home redirect: got %q, want /login", loc)
	}
}

func TestUIHomeRedirectsSignedIn(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	uiSignIn(t, a, "op")
	resp := a.Get("/")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("home: got %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/locks" {
		t.Errorf("home redirect: got %q, want /locks", loc)
	}
}

func TestUILoginPageRenders(t *testing.T) {
	a := newUIApp(t)
	resp := a.Get("/login")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login page: got %d, want 200", resp.StatusCode)
	}
	body := webapptest.Body(t, resp)
	if !strings.Contains(body, "bulma.min.css") {
		t.Error("login page did not render through the Bulma theme")
	}
	if !strings.Contains(body, `name="password"`) {
		t.Error("login page missing the password field")
	}
	if !strings.Contains(body, "csrf_token") {
		t.Error("login page missing the CSRF field")
	}
}

func TestUILoginFlow(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")

	a.Get("/login") // mint the anonymous CSRF cookie the form needs
	resp := a.PostForm("/login", "username=op&password="+uiTestPassword)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login: got %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/locks" {
		t.Errorf("login redirect: got %q, want /locks", loc)
	}

	// A wrong password re-renders the form with a message, not a 401.
	a.SignOut()
	a.Get("/login")
	bad := a.PostForm("/login", "username=op&password=wrong-password-here")
	if bad.StatusCode != http.StatusOK {
		t.Errorf("bad login: got %d, want 200 (form re-render)", bad.StatusCode)
	}
	if body := webapptest.Body(t, bad); !strings.Contains(body, "did not match") {
		t.Error("bad login page missing the failure message")
	}
}

func TestUIDashboardRequiresLogin(t *testing.T) {
	a := newUIApp(t)
	resp := a.Get("/locks")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous board: got %d, want 401", resp.StatusCode)
	}
	if body := webapptest.Body(t, resp); !strings.Contains(body, "Sign in") {
		t.Error("denial page missing the sign-in affordance")
	}
}

func TestUIDashboardRendersThemeAndLocks(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	acquireLock(t, a, "pump-1", "op")
	uiSignIn(t, a, "op")

	resp := a.Get("/locks")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("board: got %d, want 200", resp.StatusCode)
	}
	body := webapptest.Body(t, resp)
	if !strings.Contains(body, "bulma.min.css") {
		t.Error("board did not render through the Bulma theme")
	}
	if !strings.Contains(body, "Held locks") {
		t.Error("board missing its heading")
	}
	if !strings.Contains(body, "pump-1") {
		t.Error("board missing the held lock's machine")
	}
	if !strings.Contains(body, "Release") {
		t.Error("board missing the release action for the holder's own lock")
	}
}

func TestUIAcquireRequiresGrant(t *testing.T) {
	a := newUIApp(t)
	a.Account("looky", uiTestPassword) // no grants at all
	uiSignIn(t, a, "looky")
	resp := a.Get("/acquire")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("acquire without LOTO:LOCK: got %d, want 403", resp.StatusCode)
	}
}

func TestUIAcquireFormRenders(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	uiSignIn(t, a, "op")
	resp := a.Get("/acquire")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("acquire form: got %d, want 200", resp.StatusCode)
	}
	body := webapptest.Body(t, resp)
	if !strings.Contains(body, `name="machines"`) || !strings.Contains(body, `name="mode"`) {
		t.Error("acquire form missing its fields")
	}
	if strings.Contains(body, `name="force"`) {
		t.Error("acquire form shows the force checkbox to a holder without LOTO:FORCE")
	}
}

func TestUIAcquireSuccess(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	uiSignIn(t, a, "op")

	resp := a.PostForm("/acquire", "machines=pump-1&mode=write&reason=maintenance&workClass=")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("acquire: got %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/locks" {
		t.Errorf("acquire redirect: got %q, want /locks", loc)
	}
	var locks []loto.Lock
	a.DB.Find(&locks)
	if len(locks) != 1 {
		t.Errorf("locks after acquire: got %d, want 1", len(locks))
	}
}

func TestUIAcquireRefusalRenders(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	uiSignIn(t, a, "op")

	resp := a.PostForm("/acquire", "machines=nonexistent&mode=write&reason=test")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refused acquire: got %d, want 200 (form re-render)", resp.StatusCode)
	}
	body := webapptest.Body(t, resp)
	if !strings.Contains(body, "Acquisition refused") {
		t.Error("refusal page missing the refusal report")
	}
	if !strings.Contains(body, "nonexistent") {
		t.Error("refusal page missing the unknown machine")
	}
}

func TestUIReleaseOwnership(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	a.Account("other", uiTestPassword, "LOTO:LOCK")
	a.Account("breaker", uiTestPassword, "LOTO:LOCK", "LOTO:RELEASE-ANY")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	acquireLock(t, a, "pump-1", "op")

	var lock loto.Lock
	a.DB.First(&lock)

	// Another operator without RELEASE-ANY cannot release op's lock.
	uiSignIn(t, a, "other")
	if resp := a.PostForm("/locks/"+itoa(lock.ID)+"/release", "any=false"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("release by non-holder: got %d, want 303 (redirect with flash)", resp.StatusCode)
	}
	a.DB.First(&lock) // still held
	if lock.ID == 0 {
		t.Error("lock was released by a non-holder")
	}

	// A holder of RELEASE-ANY can.
	uiSignIn(t, a, "breaker")
	if resp := a.PostForm("/locks/"+itoa(lock.ID)+"/release", "any=true"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("release by RELEASE-ANY: got %d, want 303", resp.StatusCode)
	}
	var count int64
	a.DB.Model(&loto.Lock{}).Count(&count)
	if count != 0 {
		t.Errorf("locks after RELEASE-ANY release: got %d, want 0", count)
	}
}

func TestUIEventsRequiresAudit(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	a.Account("auditor", uiTestPassword, "LOTO:AUDIT")

	uiSignIn(t, a, "op")
	if resp := a.Get("/events"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("events without LOTO:AUDIT: got %d, want 403", resp.StatusCode)
	}

	uiSignIn(t, a, "auditor")
	resp := a.Get("/events")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("events with LOTO:AUDIT: got %d, want 200", resp.StatusCode)
	}
	if body := webapptest.Body(t, resp); !strings.Contains(body, "Audit log") {
		t.Error("events page missing its heading")
	}
}

func TestUICSRFRequired(t *testing.T) {
	a := newUIApp(t)
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	uiSignIn(t, a, "op")

	// A cross-site-shaped post: a session cookie but no CSRF token.
	resp := a.PostFormNoCSRF("/acquire", "machines=pump-1&mode=write&reason=x")
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("post without CSRF: got %d, want 403", resp.StatusCode)
	}
}

// itoa formats a uint for a URL path without pulling strconv into every
// assertion.
func itoa(id uint) string {
	if id == 0 {
		return "0"
	}
	digits := ""
	for id > 0 {
		digits = string(rune('0'+id%10)) + digits
		id /= 10
	}
	return digits
}
