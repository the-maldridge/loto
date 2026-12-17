package rules_test

import (
	"context"
	"fmt"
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
