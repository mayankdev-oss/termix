package storage

import (
	"context"
	"testing"
	"time"
)

func TestBuildPoolConfigDefaults(t *testing.T) {
	cfg, err := BuildPoolConfig("postgres://termix:secret@localhost:5432/termix?sslmode=disable", PoolOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.MaxConns != defaultMaxConns {
		t.Errorf("MaxConns = %d, want %d", cfg.MaxConns, defaultMaxConns)
	}
	if cfg.MinConns != defaultMinConns {
		t.Errorf("MinConns = %d, want %d", cfg.MinConns, defaultMinConns)
	}
	if cfg.MaxConnLifetime != defaultMaxConnLifetime {
		t.Errorf("MaxConnLifetime = %v, want %v", cfg.MaxConnLifetime, defaultMaxConnLifetime)
	}
	if cfg.ConnConfig.ConnectTimeout != defaultConnectTimeout {
		t.Errorf("ConnectTimeout = %v, want %v", cfg.ConnConfig.ConnectTimeout, defaultConnectTimeout)
	}
}

func TestBuildPoolConfigCustomAndClamping(t *testing.T) {
	opts := PoolOptions{
		MaxConns:       4,
		MinConns:       10,
		ConnectTimeout: 2 * time.Second,
	}
	cfg, err := BuildPoolConfig("postgres://termix:secret@localhost:5432/termix", opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.MaxConns != 4 {
		t.Errorf("MaxConns = %d, want 4", cfg.MaxConns)
	}
	if cfg.MinConns != 4 {
		t.Errorf("MinConns = %d, want clamped to MaxConns (4)", cfg.MinConns)
	}
	if cfg.ConnConfig.ConnectTimeout != 2*time.Second {
		t.Errorf("ConnectTimeout = %v, want 2s", cfg.ConnConfig.ConnectTimeout)
	}
}

func TestBuildPoolConfigErrors(t *testing.T) {
	if _, err := BuildPoolConfig("", PoolOptions{}); err == nil {
		t.Fatal("expected error for empty database URL")
	}
	if _, err := BuildPoolConfig("://not-a-valid-url", PoolOptions{}); err == nil {
		t.Fatal("expected error for invalid database URL")
	}
}

func TestNewPoolCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := NewPool(ctx, "postgres://termix:secret@127.0.0.1:1/termix?sslmode=disable", PoolOptions{
		ConnectTimeout: 100 * time.Millisecond,
	}); err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

func TestToPgxMigrateURL(t *testing.T) {
	got, err := toPgxMigrateURL("postgres://u:p@localhost:5432/db?sslmode=disable")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "pgx5://u:p@localhost:5432/db?sslmode=disable"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	got, err = toPgxMigrateURL("postgresql://u:p@localhost:5432/db")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "pgx5://u:p@localhost:5432/db" {
		t.Errorf("got %q", got)
	}

	if _, err := toPgxMigrateURL("mysql://u:p@localhost:3306/db"); err == nil {
		t.Fatal("expected error for non-postgres scheme")
	}
}
