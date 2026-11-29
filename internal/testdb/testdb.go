// Package testdb provides a fresh, migrated database for integration tests.
package testdb

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/niklucky/signal/internal/store"
)

// Open returns a store on an empty, migrated schema. Tests are skipped unless
// SIGNAL_TEST_DATABASE_URL is set. The database is wiped: never point it at
// real data.
func Open(t *testing.T) *store.Store {
	t.Helper()
	url := os.Getenv("SIGNAL_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SIGNAL_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	st, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

// Exec runs SQL directly against the test database, bypassing the store
// (e.g. to set up legacy rows a migration must repair).
func Exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SIGNAL_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// Name returns the test database name.
func Name(t *testing.T) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(os.Getenv("SIGNAL_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Database
}
