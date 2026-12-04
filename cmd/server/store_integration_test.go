//go:build integration

package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"

	"simpleagent/internal/config"
	"simpleagent/internal/obs"
)

// TestOpenStorePostgres checks the wiring: the configured driver opens the
// pool and applies the embedded migrations.
func TestOpenStorePostgres(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	cfg := config.Default()
	cfg.Store.Driver = "postgres"
	cfg.Store.Postgres.DSNEnv = "TEST_DATABASE_URL"

	st, err := openStore(context.Background(), cfg, obs.New(slog.LevelError, io.Discard))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer func() { _ = st.Close(context.Background()) }()
	if err := st.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}
