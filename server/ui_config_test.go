package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/webapp/webapptest"
)

// The configuration UI is the most delicate surface in the application:
// its writes re-posture locks that are already held. These tests drive the
// two-step confirm flow exactly as DESIGN.md requires — a first submission
// that computes and shows the impact and writes nothing, and a confirmed
// submission that commits — and check that the LOTO:CONFIG guard holds the
// whole area shut without the grant.

func TestUIConfigRequiresGrant(t *testing.T) {
	a := newUIApp(t)
	a.Account("looky", uiTestPassword) // no grants at all
	uiSignIn(t, a, "looky")
	for _, path := range []string{"/config/machines", "/config/scopes", "/config/classes"} {
		if resp := a.Get(path); resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s without LOTO:CONFIG: got %d, want 403", path, resp.StatusCode)
		}
	}
}

func TestUIMachinesListRenders(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	uiSignIn(t, a, "config")

	resp := a.Get("/config/machines")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("machines list: got %d, want 200", resp.StatusCode)
	}
	body := webapptest.Body(t, resp)
	if !strings.Contains(body, "pump-1") || !strings.Contains(body, "env=prod") {
		t.Error("machines list missing the seeded machine or its labels")
	}
}

func TestUIMachineCreate(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	uiSignIn(t, a, "config")

	labels := url.Values{"name": {"pump-1"}, "labels": {"env=prod\nrole=db"}}

	// First submission: the impact is shown and nothing is written.
	resp := a.PostFormValues("/config/machines/new", labels)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("machine create first submit: got %d, want 200 (confirmation)", resp.StatusCode)
	}
	var count int64
	a.DB.Model(&loto.Machine{}).Count(&count)
	if count != 0 {
		t.Fatalf("machine written before confirmation: got %d, want 0", count)
	}

	// The confirmed submission commits.
	labels.Set("confirm", "true")
	resp = a.PostFormValues("/config/machines/new", labels)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("machine create confirm: got %d, want 303", resp.StatusCode)
	}
	var m loto.Machine
	if err := a.DB.Where("name = ?", "pump-1").First(&m).Error; err != nil {
		t.Fatalf("machine not saved: %v", err)
	}
	if m.Labels["env"] != "prod" || m.Labels["role"] != "db" {
		t.Errorf("machine labels: got %v, want env=prod role=db", m.Labels)
	}
}

func TestUIMachineEdit(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	uiSignIn(t, a, "config")

	form := a.Get("/config/machines/pump-1/edit")
	if form.StatusCode != http.StatusOK {
		t.Fatalf("machine edit form: got %d, want 200", form.StatusCode)
	}
	if body := webapptest.Body(t, form); !strings.Contains(body, "env=prod") {
		t.Error("machine edit form missing the current labels")
	}

	changed := url.Values{"labels": {"env=staging"}, "confirm": {"true"}}
	resp := a.PostFormValues("/config/machines/pump-1/edit", changed)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("machine edit confirm: got %d, want 303", resp.StatusCode)
	}
	var m loto.Machine
	a.DB.Where("name = ?", "pump-1").First(&m)
	if m.Labels["env"] != "staging" {
		t.Errorf("machine labels after edit: got %v, want env=staging", m.Labels)
	}
}

func TestUIMachineDeleteRefusesHeld(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	acquireLock(t, a, "pump-1", "op")
	uiSignIn(t, a, "config")

	resp := a.PostForm("/config/machines/pump-1/delete", "")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete held machine: got %d, want 303 (redirect with flash)", resp.StatusCode)
	}
	var count int64
	a.DB.Model(&loto.Machine{}).Count(&count)
	if count != 1 {
		t.Errorf("machine deleted while holding a lock: got %d machines, want 1", count)
	}
}

func TestUIMachineDeleteClears(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	uiSignIn(t, a, "config")

	resp := a.PostForm("/config/machines/pump-1/delete", "")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete clear machine: got %d, want 303", resp.StatusCode)
	}
	var count int64
	a.DB.Model(&loto.Machine{}).Count(&count)
	if count != 0 {
		t.Errorf("machines after delete: got %d, want 0", count)
	}
}

func TestUIScopeCreate(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	uiSignIn(t, a, "config")

	form := url.Values{"name": {"prod"}, "selectors": {"env=prod"}, "writeLimit": {"3"}, "readLimit": {"10%"}}
	resp := a.PostFormValues("/config/scopes/new", form)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scope create first submit: got %d, want 200 (confirmation)", resp.StatusCode)
	}
	form.Set("confirm", "true")
	resp = a.PostFormValues("/config/scopes/new", form)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("scope create confirm: got %d, want 303", resp.StatusCode)
	}
	var s loto.Scope
	if err := a.DB.Where("name = ?", "prod").First(&s).Error; err != nil {
		t.Fatalf("scope not saved: %v", err)
	}
	if s.WriteLimit == nil || s.WriteLimit.Value != 3 || s.WriteLimit.Percent {
		t.Errorf("scope write limit: got %+v, want absolute 3", s.WriteLimit)
	}
	if s.ReadLimit == nil || s.ReadLimit.Value != 10 || !s.ReadLimit.Percent {
		t.Errorf("scope read limit: got %+v, want percent 10", s.ReadLimit)
	}
	// Membership was materialized: pump-1 matches env=prod.
	var members int64
	a.DB.Model(&loto.ScopeMember{}).Where("scope_id = ?", s.ID).Count(&members)
	if members != 1 {
		t.Errorf("scope members: got %d, want 1", members)
	}
}

func TestUIScopeImpactConfirmation(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	acquireLock(t, a, "pump-1", "op") // one held write lock
	uiSignIn(t, a, "config")

	// Propose a scope that matches the held lock and caps writes at zero:
	// the proposal would create a violation, so the first submission must
	// show it and write nothing.
	form := url.Values{"name": {"prod"}, "selectors": {"env=prod"}, "writeLimit": {"0"}}
	resp := a.PostFormValues("/config/scopes/new", form)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scope create first submit: got %d, want 200 (confirmation)", resp.StatusCode)
	}
	body := webapptest.Body(t, resp)
	if !strings.Contains(body, "would create violations") {
		t.Error("confirmation page missing the violation warning")
	}
	var count int64
	a.DB.Model(&loto.Scope{}).Count(&count)
	if count != 0 {
		t.Fatalf("scope written before confirmation: got %d, want 0", count)
	}

	// Confirmed, the violation is committed anyway: config changes never
	// evict held locks, they float until released.
	form.Set("confirm", "true")
	resp = a.PostFormValues("/config/scopes/new", form)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("scope create confirm: got %d, want 303", resp.StatusCode)
	}
	var s loto.Scope
	if err := a.DB.Where("name = ?", "prod").First(&s).Error; err != nil {
		t.Fatalf("scope not saved after confirmation: %v", err)
	}
}

func TestUIClassCreate(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	uiSignIn(t, a, "config")

	form := url.Values{"name": {"firmware"}, "description": {"flashing a device"}}
	resp := a.PostFormValues("/config/classes/new", form)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("class create: got %d, want 303", resp.StatusCode)
	}
	var c loto.WorkClass
	if err := a.DB.Where("name = ?", "firmware").First(&c).Error; err != nil {
		t.Fatalf("work class not saved: %v", err)
	}
	if c.Description != "flashing a device" {
		t.Errorf("work class description: got %q", c.Description)
	}
}

func TestUIClassDeleteRefusesHeld(t *testing.T) {
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	a.Account("op", uiTestPassword, "LOTO:LOCK")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod"})
	uiSignIn(t, a, "config")

	// A held lock references the class, so the class is not deletable.
	a.DB.Create(&loto.WorkClass{Name: "firmware"})
	acquireLockWithClass(t, a, "firmware", "op")

	resp := a.PostForm("/config/classes/firmware/delete", "")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete held class: got %d, want 303 (redirect with flash)", resp.StatusCode)
	}
	var count int64
	a.DB.Model(&loto.WorkClass{}).Count(&count)
	if count != 1 {
		t.Errorf("work class deleted while held: got %d, want 1", count)
	}
}
