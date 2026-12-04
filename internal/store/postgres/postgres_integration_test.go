//go:build integration

package postgres_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"simpleagent/internal/store"
	"simpleagent/internal/store/postgres"
	"simpleagent/internal/store/storetest"
)

// TestStoreContract runs the shared contract against a real database. It is
// skipped unless TEST_DATABASE_URL points at an empty, disposable Postgres.
func TestStoreContract(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()

	bootstrap, err := postgres.Open(ctx, postgres.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := bootstrap.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := bootstrap.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	storetest.Run(t, func(t *testing.T) store.Store {
		truncate(t, dsn)
		st, err := postgres.Open(ctx, postgres.Config{DSN: dsn})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close(ctx) })
		return st
	})
}

// TestMigrateIsIdempotent keeps a second Migrate from re-running the schema.
func TestMigrateIsIdempotent(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	st, err := postgres.Open(ctx, postgres.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close(ctx) }()

	for i := 0; i < 2; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("Migrate #%d: %v", i+1, err)
		}
	}
}

func truncate(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, "TRUNCATE runs, run_events, tool_invocations, usage_ledger, idempotency_keys RESTART IDENTITY CASCADE")
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
}
