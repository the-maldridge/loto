package rules_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/internal/pgtest"
	"github.com/the-maldridge/loto/rules"
)

// fleet is larger than one statement can bind parameters for: SQLite
// stops at 32766 and PostgreSQL at 65535, and a membership row takes
// two.
const fleet = 40000

func rebuildLargeScope(t *testing.T, d *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	if err := d.AutoMigrate(loto.Models...); err != nil {
		t.Fatal(err)
	}
	machines := make([]loto.Machine, fleet)
	for i := range machines {
		machines[i] = loto.Machine{Name: fmt.Sprint("m", i), Labels: loto.Labels{}}
	}
	if err := d.CreateInBatches(machines, 1000).Error; err != nil {
		t.Fatal(err)
	}
	s := loto.Scope{Name: "all", Selectors: loto.SelectorList{{}}}
	if err := d.Create(&s).Error; err != nil {
		t.Fatal(err)
	}

	// Twice: the second replaces an existing membership.
	for range 2 {
		if err := rules.RebuildScope(ctx, d, &s); err != nil {
			t.Fatal(err)
		}
		var n int64
		if err := d.Model(&loto.ScopeMember{}).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		if n != fleet {
			t.Fatalf("%d members, want %d", n, fleet)
		}
	}
}

func TestRebuildLargeScope(t *testing.T) {
	d, err := gorm.Open(sqlite.Open(t.TempDir()+"/loto.db"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	rebuildLargeScope(t, d)
}

func TestPostgresRebuildLargeScope(t *testing.T) {
	rebuildLargeScope(t, pgtest.Open(t, pgtest.DSN(t)))
}

// A machine edit moves that machine between scopes and rewrites
// nothing belonging to any other machine.
func TestRebuildMachineTouchesOnlyThatMachine(t *testing.T) {
	ctx := context.Background()
	d, err := gorm.Open(sqlite.Open(t.TempDir()+"/loto.db"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AutoMigrate(loto.Models...); err != nil {
		t.Fatal(err)
	}
	m := loto.Machine{Name: "web1", Labels: loto.Labels{"env": "prod"}}
	other := loto.Machine{Name: "web2", Labels: loto.Labels{"env": "prod"}}
	scopes := map[string]*loto.Scope{}
	for _, env := range []string{"prod", "dev"} {
		scopes[env] = &loto.Scope{Name: env, Selectors: loto.SelectorList{{MatchLabels: map[string]string{"env": env}}}}
		if err := d.Create(scopes[env]).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range []*loto.Machine{&m, &other} {
		if err := d.Create(x).Error; err != nil {
			t.Fatal(err)
		}
	}
	// A row no rebuild from labels would produce, to show whether the
	// other machine's rows are rewritten.
	planted := loto.ScopeMember{ScopeID: scopes["dev"].ID, MachineID: other.ID}
	if err := d.Create(&planted).Error; err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		labels loto.Labels
		want   []uint
	}{
		{loto.Labels{"env": "prod"}, []uint{scopes["prod"].ID}},
		{loto.Labels{"env": "dev"}, []uint{scopes["dev"].ID}},
		{loto.Labels{}, []uint{}},
	} {
		m.Labels = tc.labels
		if err := rules.RebuildMachine(ctx, d, &m); err != nil {
			t.Fatal(err)
		}
		got := []uint{}
		if err := d.Model(&loto.ScopeMember{}).Where("machine_id = ?", m.ID).
			Order("scope_id").Pluck("scope_id", &got).Error; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("labels %v: scopes %v, want %v", tc.labels, got, tc.want)
		}
		var others []loto.ScopeMember
		if err := d.Where("machine_id = ?", other.ID).Find(&others).Error; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(others, []loto.ScopeMember{planted}) {
			t.Fatalf("labels %v: another machine's rows changed: %v", tc.labels, others)
		}
	}
}
