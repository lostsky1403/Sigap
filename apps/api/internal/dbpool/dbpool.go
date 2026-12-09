// Package dbpool is the one place that turns a database URL into a
// pgxpool.Pool, so the pool size is a deliberate, reviewed number instead
// of pgxpool's silent default.
//
// Why this exists (DEFECT 2, 8 Dec 2026): the API ran on pgxpool.New with
// no MaxConns, which on the 2-vCPU VPS means a 4-connection pool
// (pgxpool's default is max(4, NumCPU)). Every admin request checks out
// several connections in sequence — auth/RBAC resolution, facility-scope
// resolution, the query itself, then the audit write (previous-hash SELECT
// + INSERT) — so a dashboard that polls 4-5 lists in parallel queued
// behind 4 connections and the admin pages read as hung for 30-90 s.
// The pool was never the whole story (the web chain also had no timeout),
// but it was the concrete, measurable half: 4 connections cannot serve
// 5 parallel lists.
//
// Sizing (VPS: 2 vCPU, Postgres max_connections=100):
//
//   - API server: 16. A burst of 3 concurrent dashboard loads × 5
//     parallel lists = 15 simultaneous checkouts; 16 serves that burst
//     instead of queueing it. Larger would not help: on 2 vCPU more than
//     ~2x vCPU active queries just contend on CPU, and each connection
//     also costs Postgres memory and lock-table headroom. The remaining
//     budget stays ample: worker 4 + transient bootstrap/ci-migrate +
//     a few admin psql sessions ≈ 25 of 100.
//   - Notification worker: 4. Its outbox loop is sequential; it never
//     needs more, and an explicit 4 keeps it from growing with NumCPU
//     on a bigger machine.
//   - Bootstrap: 2. One-shot, serial.
//
// MaxConnLifetime 30m recycles connections periodically so a half-dead
// TCP connection (e.g. after a network blip) cannot linger for the
// process lifetime; the pgxpool default is 1h. HealthCheckPeriod is
// left at the pgxpool default (1m): idle connections are already pinged
// before reuse, and there is nothing to gain by tightening it.
//
// SIGAP_DB_MAX_CONNS overrides the server default at deploy time (an
// operator tuning the pool does not need a code change). Out-of-range
// values are clamped to [1, 100] with a warning, never rejected: a
// mis-typed pool size must degrade to a sane pool, not refuse to boot.
package dbpool

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultMaxConns is the API server pool size. See the package doc for
// the sizing calculation.
const DefaultMaxConns = 16

// WorkerMaxConns is the notification-worker pool size. Its outbox loop
// is sequential; 4 is headroom, not a target.
const WorkerMaxConns = 4

// BootstrapMaxConns is the bootstrap one-shot pool size.
const BootstrapMaxConns = 2

// MaxConnLifetime bounds how long one pooled connection lives before it
// is closed and replaced.
const MaxConnLifetime = 30 * time.Minute

// maxConnsEnv is the override variable read by New.
const maxConnsEnv = "SIGAP_DB_MAX_CONNS"

// Config parses dbURL and applies the pool sizing for maxConns. It does
// not connect: callers that need a live pool pass the result to
// pgxpool.NewWithConfig, and tests assert on the returned config
// without a database.
func Config(dbURL string, maxConns int) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	if maxConns < 1 {
		maxConns = 1
	}
	if maxConns > 100 {
		maxConns = 100
	}
	cfg.MaxConns = int32(maxConns)
	cfg.MaxConnLifetime = MaxConnLifetime
	return cfg, nil
}

// New builds the API server pool: the documented default size, or
// SIGAP_DB_MAX_CONNS when the operator set it.
func New(ctx context.Context, dbURL string) (*pgxpool.Pool, error) {
	maxConns := DefaultMaxConns
	if v := os.Getenv(maxConnsEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			maxConns = n
		} else {
			slog.Warn("dbpool: invalid SIGAP_DB_MAX_CONNS, using default",
				"value", v, "default", DefaultMaxConns)
		}
	}
	return NewWithMaxConns(ctx, dbURL, maxConns)
}

// NewWithMaxConns builds a pool with an explicit size, for the processes
// whose demand is known and smaller than the server's (worker,
// bootstrap). The size is clamped to [1, 100] with a warning when the
// caller asked for something outside it.
func NewWithMaxConns(ctx context.Context, dbURL string, maxConns int) (*pgxpool.Pool, error) {
	clamped := maxConns
	if clamped < 1 {
		clamped = 1
	}
	if clamped > 100 {
		clamped = 100
	}
	if clamped != maxConns {
		slog.Warn("dbpool: pool size clamped", "requested", maxConns, "effective", clamped)
	}
	cfg, err := Config(dbURL, clamped)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	slog.Info("dbpool: pool created", "max_conns", clamped)
	return pool, nil
}
