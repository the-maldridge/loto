package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
	"github.com/the-maldridge/loto/rules"
)

// fakeChecker is a Checker whose verdicts the test controls.
type fakeChecker struct {
	allow    bool
	err      error
	miss     bool // omit verdicts entirely
	calls    int
	gotReq   []core.CheckRequest
	gotScope string
}

func (f *fakeChecker) CheckBatch(_ context.Context, scope string, reqs []core.CheckRequest) ([]core.CheckResult, error) {
	f.calls++
	f.gotScope = scope
	f.gotReq = reqs
	if f.err != nil {
		return nil, f.err
	}
	if f.miss {
		return nil, nil
	}
	results := make([]core.CheckResult, 0, len(reqs))
	for _, rq := range reqs {
		results = append(results, core.CheckResult{
			Machine:    rq.Machine,
			Allow:      f.allow,
			Reason:     "maintenance freeze",
			RetryAfter: "10m",
		})
	}
	return results, nil
}

func checkedScope(t *testing.T, f *fixture, name string) loto.Scope {
	t.Helper()
	s := loto.Scope{
		Name:      name,
		Selectors: loto.SelectorList{{}},
		Checkers:  []loto.CheckerConfig{{Name: "freeze", URL: "http://example.invalid/check"}},
	}
	if err := f.db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildScope(context.Background(), f.db, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCheckerAllowsAcquisition(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	checkedScope(t, f, "everything")

	fake := &fakeChecker{allow: true}
	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker { return fake })

	result, err := f.acquire(t, humanWrite("web1"))
	if err != nil {
		t.Fatalf("acquisition refused: %v", err)
	}
	if len(result.Locks) != 1 {
		t.Fatalf("expected 1 lock, got %d", len(result.Locks))
	}
	if fake.calls != 1 {
		t.Fatalf("expected 1 checker call, got %d", fake.calls)
	}
	if fake.gotScope != "everything" {
		t.Fatalf("checker asked about scope %q", fake.gotScope)
	}
	if len(fake.gotReq) != 1 || fake.gotReq[0].Machine != "web1" {
		t.Fatalf("checker asked about %+v", fake.gotReq)
	}
	if got := fake.gotReq[0].Labels["role"]; got != "web" {
		t.Fatalf("checker did not receive labels, got %v", fake.gotReq[0].Labels)
	}
}

func TestCheckerDenialRefusesAndCreatesNothing(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	checkedScope(t, f, "everything")

	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker {
		return &fakeChecker{allow: false}
	})

	_, err := f.acquire(t, humanWrite("web1"))
	refusals := refusalsOf(t, err)
	if len(refusals) != 1 {
		t.Fatalf("expected 1 refusal, got %v", refusals)
	}
	if refusals[0].Machine != "web1" || refusals[0].Scope != "everything" {
		t.Fatalf("unexpected refusal: %+v", refusals[0])
	}
	if !contains(refusals[0].Reason, "maintenance freeze") || !contains(refusals[0].Reason, "10m") {
		t.Fatalf("refusal lost the checker's reason or retry hint: %q", refusals[0].Reason)
	}
	var count int64
	f.db.Model(&loto.Lock{}).Count(&count)
	if count != 0 {
		t.Fatalf("checker denial still created %d locks", count)
	}
}

func TestCheckerFailureFailsClosed(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	checkedScope(t, f, "everything")

	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker {
		return &fakeChecker{err: errors.New("connection refused")}
	})

	_, err := f.acquire(t, humanWrite("web1"))
	refusals := refusalsOf(t, err)
	if len(refusals) != 1 || !contains(refusals[0].Reason, "unreachable") {
		t.Fatalf("unreachable checker did not fail closed: %v", refusals)
	}
}

func TestMissingVerdictRefuses(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	checkedScope(t, f, "everything")

	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker {
		return &fakeChecker{miss: true}
	})

	_, err := f.acquire(t, humanWrite("web1"))
	refusals := refusalsOf(t, err)
	if len(refusals) != 1 || !contains(refusals[0].Reason, "no verdict") {
		t.Fatalf("silent checker did not refuse: %v", refusals)
	}
}

func TestCheckerAggregatesWithLimitRefusals(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	f.machine(t, "web2", loto.Labels{"role": "web"})

	one := loto.LimitValue{Value: 1}
	f.scope(t, "everything", loto.SelectorList{{}}, &one, nil, nil)
	checked := loto.Scope{
		Name:      "checked",
		Selectors: loto.SelectorList{{}},
		Checkers:  []loto.CheckerConfig{{Name: "freeze", URL: "http://example.invalid/check"}},
	}
	if err := f.db.Create(&checked).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildScope(context.Background(), f.db, &checked); err != nil {
		t.Fatal(err)
	}

	fake := &fakeChecker{allow: true}
	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker { return fake })

	// web1 acquires first and fills the one write slot.
	if _, err := f.acquire(t, humanWrite("web1")); err != nil {
		t.Fatalf("web1 acquisition failed: %v", err)
	}

	// Now the checker turns against us, and web2 is refused by the
	// checker and, independently, by the limit. One report must
	// carry both.
	fake.allow = false
	_, err := f.acquire(t, humanWrite("web2"))
	refusals := refusalsOf(t, err)
	var sawChecker, sawLimit bool
	for _, r := range refusals {
		if r.Machine == "web2" && contains(r.Reason, "freeze") {
			sawChecker = true
		}
		if contains(r.Reason, "limit") || contains(r.Reason, "write") {
			sawLimit = true
		}
	}
	if !sawChecker {
		t.Fatalf("refusal report lost the checker refusal: %v", refusals)
	}
	if !sawLimit {
		t.Fatalf("refusal report lost the limit refusal: %v", refusals)
	}
}

func TestForceSkipsCheckers(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})
	checkedScope(t, f, "everything")

	fake := &fakeChecker{allow: false}
	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker { return fake })

	req := humanWrite("web1")
	req.Force = true
	if _, err := f.acquire(t, req); err != nil {
		t.Fatalf("forced acquisition refused: %v", err)
	}
	if fake.calls != 0 {
		t.Fatalf("force consulted the checker %d times", fake.calls)
	}
}

func TestRenewNeverConsultsCheckers(t *testing.T) {
	f := newFixture(t)
	f.machine(t, "web1", loto.Labels{"role": "web"})

	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker {
		return &fakeChecker{allow: true}
	})
	result, err := f.acquire(t, humanWrite("web1"))
	if err != nil {
		t.Fatal(err)
	}

	fake := &fakeChecker{allow: false}
	f.e.WithCheckerFactory(func(loto.CheckerConfig) core.Checker { return fake })

	if _, err := f.e.Renew(context.Background(), result.Locks[0].ID, "ada", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := f.e.Release(context.Background(), result.Locks[0].ID, "ada", false); err != nil {
		t.Fatal(err)
	}
	if fake.calls != 0 {
		t.Fatalf("renew or release consulted the checker %d times", fake.calls)
	}
}

func TestWebhookCheckerRoundTrip(t *testing.T) {
	var got core.CheckRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Scope    string              `json:"scope"`
			Requests []core.CheckRequest `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Scope != "prod" || len(req.Requests) != 1 {
			t.Errorf("unexpected payload: %+v", req)
		}
		got = req.Requests[0]
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			Results []core.CheckResult `json:"results"`
		}{Results: []core.CheckResult{{
			Machine:    "web1",
			Allow:      false,
			Reason:     "freeze in effect",
			RetryAfter: "1h",
		}}})
	}))
	defer srv.Close()

	checker := &core.WebhookChecker{Name: "freeze", URL: srv.URL}
	results, err := checker.CheckBatch(context.Background(), "prod", []core.CheckRequest{
		{Machine: "web1", Labels: loto.Labels{"role": "web"}, Scope: "prod", Mode: loto.ModeWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Allow || results[0].RetryAfter != "1h" {
		t.Fatalf("unexpected results: %+v", results)
	}
	if got.Labels["role"] != "web" {
		t.Fatalf("webhook did not carry labels: %+v", got)
	}
}

func TestWebhookCheckerHTTPErrorsAreErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	checker := &core.WebhookChecker{Name: "freeze", URL: srv.URL}
	if _, err := checker.CheckBatch(context.Background(), "prod", nil); err == nil {
		t.Fatal("expected an error for a 500 response")
	}
}

func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
