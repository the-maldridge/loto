package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/db"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/rules"
	"github.com/the-maldridge/loto/server"
)

const testPassword = "correct-horse-battery-staple"

// newApp builds a test application: the loto schema, authentication,
// and the registered API.
func newApp(t *testing.T) *webapptest.App {
	t.Helper()
	a := webapptest.NewApp(t,
		webapp.WithDBOptions(db.WithAutoMigrate(loto.Models...)),
	)
	a.InstallAuth()
	server.Register(a.App, core.New(a.DB.Raw()))
	return a
}

// seed adds a machine and rebuilds membership, the way the config
// endpoints would.
func seed(t *testing.T, a *webapptest.App, name string, labels loto.Labels) {
	t.Helper()
	m := loto.Machine{Name: name, Labels: labels}
	if err := a.DB.Create(&m).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildMachine(context.Background(), a.DB.Raw(), &m); err != nil {
		t.Fatal(err)
	}
}

func seedScope(t *testing.T, a *webapptest.App, name string, selectors loto.SelectorList, writeLimit *loto.LimitValue) {
	t.Helper()
	s := loto.Scope{Name: name, Selectors: selectors, WriteLimit: writeLimit}
	if err := a.DB.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildScope(context.Background(), a.DB.Raw(), &s); err != nil {
		t.Fatal(err)
	}
}

// signIn signs in and then makes one safe request, which is what
// refreshes the CSRF cookie so it is bound to the new identity: the
// token issued before the login belongs to nobody, and the middleware
// re-issues on identity change. Whatever the warm-up answers, the
// cookie jar ends up holding a token the next request can use.
func signIn(t *testing.T, a *webapptest.App, identity string) {
	t.Helper()
	a.SignIn(identity)
	a.Get("/api/v1/locks")
}

// jsonRequest issues a JSON request with the CSRF token the client
// currently holds, which is what a browser-driven JSON caller does.
func jsonRequest(t *testing.T, a *webapptest.App, method, path string, body any) *http.Response {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token := a.CSRFToken(); token != "" {
		req.Header.Set("X-CSRF-Token", token)
	}
	return a.Do(req)
}

func decode(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		t.Fatalf("decoding %s %s: %v", resp.Request.Method, resp.Request.URL, err)
	}
}

// acquireParams is the common human write request.
func acquireParams(machines ...string) api.AcquireParams {
	return api.AcquireParams{
		Machines: machines,
		Mode:     loto.ModeWrite,
		Reason:   "kernel upgrade",
	}
}

func TestAcquireListRelease(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seedScope(t, a, "all", loto.SelectorList{{}}, nil)

	signIn(t, a, "op")

	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("web1"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("acquire: got %d", resp.StatusCode)
	}
	var acquired api.AcquireResponse
	decode(t, resp, &acquired)
	if len(acquired.Locks) != 1 || acquired.Locks[0].Machine != "web1" {
		t.Fatalf("unexpected locks: %+v", acquired.Locks)
	}
	if acquired.Locks[0].Holder != "op" || acquired.Locks[0].HolderKind != loto.HolderHuman {
		t.Fatalf("unexpected holder: %+v", acquired.Locks[0])
	}
	lockID := acquired.Locks[0].ID

	resp = jsonRequest(t, a, http.MethodGet, "/api/v1/locks", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list: got %d", resp.StatusCode)
	}
	var listed struct {
		Locks []api.Lock `json:"locks"`
	}
	decode(t, resp, &listed)
	if len(listed.Locks) != 1 {
		t.Fatalf("expected 1 held lock, got %d", len(listed.Locks))
	}

	resp = jsonRequest(t, a, http.MethodDelete, "/api/v1/locks/"+itoa(lockID), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("release: got %d", resp.StatusCode)
	}

	resp = jsonRequest(t, a, http.MethodGet, "/api/v1/locks", nil)
	decode(t, resp, &listed)
	if len(listed.Locks) != 0 {
		t.Fatalf("expected no held locks after release, got %d", len(listed.Locks))
	}
}

func TestAcquireRefusalCarriesFullReport(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seed(t, a, "web2", loto.Labels{"role": "web"})
	one := loto.LimitValue{Value: 1}
	seedScope(t, a, "all", loto.SelectorList{{}}, &one)

	signIn(t, a, "op")

	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("web1"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first acquire: got %d", resp.StatusCode)
	}

	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("web2"))
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("second acquire: got %d, want 422", resp.StatusCode)
	}
	var refusal api.AcquireResponse
	decode(t, resp, &refusal)
	if len(refusal.Locks) != 0 {
		t.Fatalf("refusal created locks: %+v", refusal.Locks)
	}
	if len(refusal.Refusals) == 0 {
		t.Fatal("refusal carried no report")
	}
	var sawScope bool
	for _, r := range refusal.Refusals {
		if r.Scope == "all" {
			sawScope = true
		}
	}
	if !sawScope {
		t.Fatalf("report does not name the violated scope: %+v", refusal.Refusals)
	}
}

func TestPermissionGating(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")
	a.Account("looky", testPassword)
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seedScope(t, a, "all", loto.SelectorList{{}}, nil)

	signIn(t, a, "looky")
	resp := jsonRequest(t, a, http.MethodGet, "/api/v1/locks", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ungrouped caller: got %d, want 403", resp.StatusCode)
	}

	signIn(t, a, "op")
	resp = jsonRequest(t, a, http.MethodGet, "/api/v1/locks", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grouped caller: got %d, want 200", resp.StatusCode)
	}
}

func TestReleaseAnyGating(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")
	a.Account("releaser", testPassword, "LOTO:LOCK", "LOTO:RELEASE-ANY")
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seedScope(t, a, "all", loto.SelectorList{{}}, nil)

	signIn(t, a, "op")
	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("web1"))
	var acquired api.AcquireResponse
	decode(t, resp, &acquired)
	lockID := itoa(acquired.Locks[0].ID)

	// op without RELEASE-ANY cannot release anyone's lock, including
	// their own widened ask.
	signIn(t, a, "op")
	resp = jsonRequest(t, a, http.MethodDelete, "/api/v1/locks/"+lockID+"?any=true", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("any-release without the grant: got %d, want 403", resp.StatusCode)
	}

	signIn(t, a, "releaser")
	resp = jsonRequest(t, a, http.MethodDelete, "/api/v1/locks/"+lockID, nil)
	if resp.StatusCode < 400 {
		t.Fatalf("plain release by non-holder: got %d, want a refusal", resp.StatusCode)
	}
	resp = jsonRequest(t, a, http.MethodDelete, "/api/v1/locks/"+lockID+"?any=true", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("any-release with the grant: got %d, want 204", resp.StatusCode)
	}
}

func TestForceRequiresForceGrant(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")
	a.Account("chief", testPassword, "LOTO:ADMIN")
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seedScope(t, a, "all", loto.SelectorList{{}}, nil)

	signIn(t, a, "op")
	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("web1"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup acquire: got %d", resp.StatusCode)
	}

	// op has no LOTO:FORCE.
	params := acquireParams("web1")
	params.Force = true
	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/locks", params)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("force without the grant: got %d, want 403", resp.StatusCode)
	}

	// LOTO:ADMIN implies LOTO:FORCE.
	signIn(t, a, "chief")
	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/locks", params)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("admin force: got %d, want 201: %s", resp.StatusCode, body)
	}
	var forced api.AcquireResponse
	decode(t, resp, &forced)
	if len(forced.Cancelled) != 1 {
		t.Fatalf("force cancelled %+v, want 1", forced.Cancelled)
	}
}

func TestConfigEndpointsAndImpact(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")
	a.Account("config", testPassword, "LOTO:CONFIG")
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seed(t, a, "db1", loto.Labels{"role": "db"})

	signIn(t, a, "config")

	// A scope over the db machines, one write at a time.
	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/scopes", api.ScopeParams{
		Name:       "dbs",
		Selectors:  loto.SelectorList{{MatchLabels: map[string]string{"role": "db"}}},
		WriteLimit: &loto.LimitValue{Value: 1},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put scope: got %d", resp.StatusCode)
	}

	// Impact of tightening the limit to zero, with db1 locked.
	signIn(t, a, "op")
	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("db1"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("lock db1: got %d", resp.StatusCode)
	}

	signIn(t, a, "config")
	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/config/impact", api.ImpactRequest{
		Scope: &api.ScopeParams{
			Name:       "dbs",
			Selectors:  loto.SelectorList{{MatchLabels: map[string]string{"role": "db"}}},
			WriteLimit: &loto.LimitValue{Value: 0},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("impact: got %d", resp.StatusCode)
	}
	var report api.ImpactReport
	decode(t, resp, &report)
	if len(report.Scopes) != 1 {
		t.Fatalf("expected 1 scope in report, got %+v", report.Scopes)
	}
	imp := report.Scopes[0]
	if imp.Population != 1 || imp.HeldWrites != 1 {
		t.Fatalf("unexpected counts: %+v", imp)
	}
	if len(imp.Violations) == 0 {
		t.Fatal("tightening the limit to zero reported no violation")
	}

	// A machine relabelled out of the scope reports the scope it
	// would no longer belong to as absent, and no violation.
	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/config/impact", api.ImpactRequest{
		Machine: &api.MachineParams{
			Name:   "db1",
			Labels: loto.Labels{"role": "web"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("machine impact: got %d", resp.StatusCode)
	}
	decode(t, resp, &report)
	for _, imp := range report.Scopes {
		if len(imp.Violations) != 0 {
			t.Fatalf("relabel out of scope reported a violation: %+v", imp)
		}
	}
}

func TestConfigRequiresConfigGrant(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")

	signIn(t, a, "op")
	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/machines", api.MachineParams{
		Name:   "web9",
		Labels: loto.Labels{"role": "web"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("machine write without the grant: got %d, want 403", resp.StatusCode)
	}
}

func TestMachineEndpointRebuildsMembership(t *testing.T) {
	a := newApp(t)
	a.Account("config", testPassword, "LOTO:CONFIG")

	signIn(t, a, "config")
	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/machines", api.MachineParams{
		Name:   "db2",
		Labels: loto.Labels{"role": "db"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put machine: got %d", resp.StatusCode)
	}

	var count int64
	a.DB.Model(&loto.ScopeMember{}).Count(&count)
	if count != 0 {
		t.Fatalf("machine added with no scopes defined created %d members", count)
	}

	// A scope defined afterwards picks the machine up through the
	// materialized membership, which is what the endpoint's rebuild
	// keeps honest.
	seedScope(t, a, "dbs", loto.SelectorList{{MatchLabels: map[string]string{"role": "db"}}}, nil)
	var members []loto.ScopeMember
	a.DB.Where("scope_id = (SELECT id FROM scopes WHERE name = 'dbs')").Find(&members)
	if len(members) != 1 {
		t.Fatalf("expected db2 in dbs membership, got %d", len(members))
	}
}

func TestEventsEndpoint(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK", "LOTO:AUDIT")
	a.Account("auditor", testPassword, "LOTO:AUDIT")
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seedScope(t, a, "all", loto.SelectorList{{}}, nil)

	signIn(t, a, "op")
	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("web1"))
	var acquired api.AcquireResponse
	decode(t, resp, &acquired)
	lockID := itoa(acquired.Locks[0].ID)
	resp = jsonRequest(t, a, http.MethodDelete, "/api/v1/locks/"+lockID, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("release: got %d", resp.StatusCode)
	}

	signIn(t, a, "auditor")
	resp = jsonRequest(t, a, http.MethodGet, "/api/v1/events?machine=web1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events: got %d", resp.StatusCode)
	}
	var out struct {
		Events []api.Event `json:"events"`
	}
	decode(t, resp, &out)
	var sawAcquired, sawReleased bool
	for _, e := range out.Events {
		sawAcquired = sawAcquired || e.Action == loto.EventAcquired
		sawReleased = sawReleased || e.Action == loto.EventReleased
		if e.Machine != "web1" {
			t.Fatalf("event for the wrong machine: %+v", e)
		}
	}
	if !sawAcquired || !sawReleased {
		t.Fatalf("audit trail lost transitions: %+v", out.Events)
	}
}

func TestRenewEndpoint(t *testing.T) {
	a := newApp(t)
	a.Account("op", testPassword, "LOTO:LOCK")
	seed(t, a, "web1", loto.Labels{"role": "web"})
	seedScope(t, a, "all", loto.SelectorList{{}}, nil)

	signIn(t, a, "op")
	resp := jsonRequest(t, a, http.MethodPost, "/api/v1/locks", acquireParams("web1"))
	var acquired api.AcquireResponse
	decode(t, resp, &acquired)
	lockID := itoa(acquired.Locks[0].ID)

	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/locks/"+lockID+"/renew",
		api.RenewParams{TTLSeconds: 3600})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("renew: got %d", resp.StatusCode)
	}
	var renewed api.Lock
	decode(t, resp, &renewed)
	if renewed.ExpiresAt == nil {
		t.Fatal("renewed lock has no expiry")
	}

	resp = jsonRequest(t, a, http.MethodPost, "/api/v1/locks/"+lockID+"/renew",
		api.RenewParams{TTLSeconds: 0})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("zero ttl: got %d, want 400", resp.StatusCode)
	}
}

func itoa(id uint) string {
	return strconv.FormatUint(uint64(id), 10)
}
