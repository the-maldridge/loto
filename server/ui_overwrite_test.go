package server

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/rules"
)

func configApp(t *testing.T) *webapptest.App {
	t.Helper()
	a := newUIApp(t)
	a.Account("config", uiTestPassword, "LOTO:CONFIG")
	seedUIMachine(t, a, "pump-1", loto.Labels{"env": "prod", "role": "db"})
	uiSignIn(t, a, "config")
	return a
}

func seedScopeRow(t *testing.T, a *webapptest.App, s loto.Scope) {
	t.Helper()
	if err := a.DB.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	if err := rules.RebuildScope(context.Background(), a.DB.Raw(), &s); err != nil {
		t.Fatal(err)
	}
}

func loadScope(t *testing.T, a *webapptest.App, name string) loto.Scope {
	t.Helper()
	var s loto.Scope
	if err := a.DB.Where("name = ?", name).First(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

// Selectors the textarea cannot express must survive an edit of the
// scope's limits.
func TestUIScopeEditKeepsUnrepresentableSelectors(t *testing.T) {
	exists := loto.SelectorRequirement{Key: "role", Operator: "Exists"}
	for name, selectors := range map[string]loto.SelectorList{
		"labels and expressions": {{MatchLabels: map[string]string{"role": "db"}, MatchExpressions: []loto.SelectorRequirement{exists}}},
		"expressions only":       {{MatchLabels: map[string]string{"env": "prod"}}, {MatchExpressions: []loto.SelectorRequirement{exists}}},
		"comma in a value":       {{MatchLabels: map[string]string{"role": "db,web"}}},
	} {
		t.Run(name, func(t *testing.T) {
			a := configApp(t)
			seedScopeRow(t, a, loto.Scope{Name: "prod", Selectors: selectors})

			page := webapptest.Body(t, a.Get("/config/scopes/prod/edit"))
			if strings.Contains(page, `name="selectors"`) {
				t.Error("selectors are offered for editing")
			}

			// What the old form would have posted back.
			resp := a.PostFormValues("/config/scopes/prod/edit", url.Values{
				"selectors":  {formatSelectors(selectors)},
				"writeLimit": {"5"},
				"confirm":    {"true"},
			})
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("edit: got %d, want 303", resp.StatusCode)
			}
			got := loadScope(t, a, "prod")
			if !reflect.DeepEqual(got.Selectors, selectors) {
				t.Errorf("selectors changed: got %+v, want %+v", got.Selectors, selectors)
			}
			if got.WriteLimit == nil || got.WriteLimit.Value != 5 {
				t.Errorf("write limit not saved: %+v", got.WriteLimit)
			}
		})
	}
}

// The "new" forms create; they must never replace what already exists,
// on either the preview or the confirming submission.
func TestUINewRefusesExisting(t *testing.T) {
	a := configApp(t)
	seedScopeRow(t, a, loto.Scope{
		Name:        "prod",
		Selectors:   loto.SelectorList{{MatchLabels: map[string]string{"env": "prod"}}},
		WriteLimit:  &loto.LimitValue{Value: 1},
		ClassLimits: []loto.ClassLimit{{Class: "firmware", Max: loto.LimitValue{Value: 1}}},
	})
	if err := a.DB.Create(&loto.WorkClass{Name: "firmware", Description: "original"}).Error; err != nil {
		t.Fatal(err)
	}
	before := loadScope(t, a, "prod")

	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{"/config/scopes/new", url.Values{"name": {"prod"}, "selectors": {"*"}}},
		{"/config/machines/new", url.Values{"name": {"pump-1"}, "labels": {"env=dev"}}},
		{"/config/classes/new", url.Values{"name": {"firmware"}, "description": {"replaced"}}},
	} {
		for _, confirm := range []string{"", "true"} {
			tc.form.Set("confirm", confirm)
			resp := a.PostFormValues(tc.path, tc.form)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s confirm=%q: got %d, want 200", tc.path, confirm, resp.StatusCode)
			}
			if body := webapptest.Body(t, resp); !strings.Contains(body, "already exists") {
				t.Errorf("%s confirm=%q: page does not say the name is taken", tc.path, confirm)
			}
		}
	}

	if after := loadScope(t, a, "prod"); !reflect.DeepEqual(after, before) {
		t.Errorf("scope changed: got %+v, want %+v", after, before)
	}
	var m loto.Machine
	a.DB.Where("name = ?", "pump-1").First(&m)
	if m.Labels["env"] != "prod" {
		t.Errorf("machine labels changed: %+v", m.Labels)
	}
	var c loto.WorkClass
	a.DB.Where("name = ?", "firmware").First(&c)
	if c.Description != "original" {
		t.Errorf("class description changed: %q", c.Description)
	}
}
