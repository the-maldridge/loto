// Package pgtest gives a test its own PostgreSQL schema. Tests that
// need one are skipped unless LOTO_TEST_POSTGRES_DSN is set.
package pgtest

import (
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// EnvDSN names the variable holding a postgres:// URL to test against.
const EnvDSN = "LOTO_TEST_POSTGRES_DSN"

// DSN creates an empty schema, drops it when the test ends, and
// returns a DSN whose search path is that schema.
func DSN(t *testing.T) string {
	t.Helper()
	base := os.Getenv(EnvDSN)
	if base == "" {
		t.Skip(EnvDSN + " is not set")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	admin := Open(t, base)
	schema := fmt.Sprintf("loto_test_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// Open connects to dsn and closes the pool when the test ends.
func Open(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	d, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := d.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(20)
	t.Cleanup(func() { sqlDB.Close() })
	return d
}
