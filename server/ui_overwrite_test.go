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
