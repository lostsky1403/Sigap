package dbpool

import (
	"context"
	"testing"
	"time"
)

const testDBURL = "postgres://sigap:sigap@localhost:5432/sigap?sslmode=disable"

// TestConfig_SetsExplicitMaxConns pins the DEFECT 2 fix at the config
// level: the pool must carry the size this package documents, not
// pgxpool's silent default (max(4, NumCPU) = 4 on the 2-vCPU VPS).
// No database is needed: ParseConfig never connects.
func TestConfig_SetsExplicitMaxConns(t *testing.T) {
	cfg, err := Config(testDBURL, DefaultMaxConns)
	if err != nil {
		t.Fatalf("Config: %v", err)
	}
	if cfg.MaxConns != DefaultMaxConns {
		t.Fatalf("MaxConns = %d, want %d (the documented server default)", cfg.MaxConns, DefaultMaxConns)
	}
	if cfg.MaxConns == 4 {
		t.Fatalf("MaxConns fell back to the pgxpool default 4 — the DEFECT 2 pool is back")
	}
}

func TestConfig_MaxConnLifetime(t *testing.T) {
	cfg, err := Config(testDBURL, DefaultMaxConns)
	if err != nil {
		t.Fatalf("Config: %v", err)
	}
	if cfg.MaxConnLifetime != 30*time.Minute {
		t.Fatalf("MaxConnLifetime = %v, want 30m", cfg.MaxConnLifetime)
	}
}

// TestConfig_ClampsOutOfRange proves the clamp: a caller asking for 0
// or 500 connections gets a usable pool, not an error and not a
// 500-connection pool against a 100-connection Postgres.
func TestConfig_ClampsOutOfRange(t *testing.T) {
	for _, tc := range []struct {
		in   int
		want int32
	}{
		{0, 1},
		{-5, 1},
		{500, 100},
		{16, 16},
	} {
		cfg, err := Config(testDBURL, tc.in)
		if err != nil {
			t.Fatalf("Config(%d): %v", tc.in, err)
		}
		if cfg.MaxConns != tc.want {
			t.Fatalf("Config(%d).MaxConns = %d, want %d", tc.in, cfg.MaxConns, tc.want)
		}
	}
}

func TestConfig_InvalidURL(t *testing.T) {
	if _, err := Config("://not a url", 16); err == nil {
		t.Fatalf("Config with an invalid URL must fail, got nil error")
	}
}

// TestNew_EnvOverride proves the operator override end to end: with
// SIGAP_DB_MAX_CONNS set, New builds a pool carrying that size. The
// URL points at a dead host on purpose — with MinConns=0 pgxpool
// creates the pool lazily, so no connection is attempted and no
// database is needed to prove the size landed.
func TestNew_EnvOverride(t *testing.T) {
	t.Setenv("SIGAP_DB_MAX_CONNS", "24")
	pool, err := New(context.Background(), testDBURL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer pool.Close()
	if got := pool.Config().MaxConns; got != 24 {
		t.Fatalf("pool MaxConns = %d, want 24 from SIGAP_DB_MAX_CONNS", got)
	}
}

// TestNew_DefaultSize is the same proof without the override: a plain
// New carries the documented 16, never the pgxpool default.
func TestNew_DefaultSize(t *testing.T) {
	t.Setenv("SIGAP_DB_MAX_CONNS", "")
	pool, err := New(context.Background(), testDBURL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer pool.Close()
	if got := pool.Config().MaxConns; got != DefaultMaxConns {
		t.Fatalf("pool MaxConns = %d, want %d", got, DefaultMaxConns)
	}
}

// TestNew_InvalidEnvValueFallsBackToDefault: a mis-typed override must
// degrade to the sane default, not refuse to boot.
func TestNew_InvalidEnvValueFallsBackToDefault(t *testing.T) {
	t.Setenv("SIGAP_DB_MAX_CONNS", "not-a-number")
	pool, err := New(context.Background(), testDBURL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer pool.Close()
	if got := pool.Config().MaxConns; got != DefaultMaxConns {
		t.Fatalf("pool MaxConns = %d, want default %d on invalid override", got, DefaultMaxConns)
	}
}

// TestNewWithMaxConns_WorkerSize pins the worker's explicit 4.
func TestNewWithMaxConns_WorkerSize(t *testing.T) {
	pool, err := NewWithMaxConns(context.Background(), testDBURL, WorkerMaxConns)
	if err != nil {
		t.Fatalf("NewWithMaxConns: %v", err)
	}
	defer pool.Close()
	if got := pool.Config().MaxConns; got != 4 {
		t.Fatalf("pool MaxConns = %d, want 4 (worker size)", got)
	}
}
