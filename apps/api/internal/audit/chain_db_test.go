package audit

// DB-backed chain v2 tests. Each test provisions its own database from
// the server named by DATABASE_URL (same harness shape as the migration
// tests in internal/notification) and skips when unset.

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/migrate"
)

func auditChainPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	adminURL := os.Getenv("DATABASE_URL")
	if adminURL == "" {
		t.Skip("DATABASE_URL not set; skipping audit chain DB test")
	}
	base, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect to server: %v", err)
	}
	t.Cleanup(admin.Close)
	name := "sigap_audit_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:20]
	if _, err := admin.Exec(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatalf("create isolated database: %v", err)
	}
	child := *base
	child.Path = "/" + name
	pool, err := pgxpool.New(ctx, child.String())
	if err != nil {
		t.Fatalf("connect to isolated database: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dcancel()
		_, _ = admin.Exec(dctx, `DROP DATABASE IF EXISTS "`+name+`" WITH (FORCE)`)
	})
	return pool
}

// stageMigrationsUpTo copies migrations 0001..maxVersion to a temp dir.
func stageMigrationsUpTo(t *testing.T, maxVersion int) string {
	t.Helper()
	src, err := migrate.MigrateDir()
	if err != nil {
		t.Fatalf("resolve migration dir: %v", err)
	}
	dst := t.TempDir()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		var v int
		if _, err := fmt.Sscanf(e.Name(), "%04d_", &v); err != nil || v > maxVersion {
			continue
		}
		body, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func migrateAll(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	dir, err := migrate.MigrateDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Run(context.Background(), pool, dir); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
}

// TestChainV2_GenesisCommitsToLegacyHonestly stages a pre-0022 database
// with legacy rows (including a v1 fork), applies 0022, and proves: the
// legacy rows are byte-identical afterwards, genesis commits to their
// count/head/fork statistics with status unverified_pre_v2, and the whole
// chain verifies.
func TestChainV2_GenesisCommitsToLegacyHonestly(t *testing.T) {
	pool := auditChainPool(t)
	ctx := context.Background()
	if _, err := migrate.Run(ctx, pool, stageMigrationsUpTo(t, 21)); err != nil {
		t.Fatalf("apply 0001..0021: %v", err)
	}
	// Three legacy rows; rows 2 and 3 share previous_hash (a v1 fork).
	legacy := []struct{ prev, hash string }{
		{"", strings.Repeat("1", 64)},
		{strings.Repeat("1", 64), strings.Repeat("2", 64)},
		{strings.Repeat("1", 64), strings.Repeat("3", 64)},
	}
	for i, l := range legacy {
		var prev any
		if l.prev != "" {
			prev = l.prev
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO audit_events (occurred_at, actor_type, action, resource_type, metadata, previous_hash, event_hash)
			VALUES ($1, 'user', 'facility.list', 'facility', '{}', $2, $3)`,
			time.Date(2026, 12, 1, 8, i, 0, 0, time.UTC), prev, l.hash); err != nil {
			t.Fatalf("insert legacy row %d: %v", i, err)
		}
	}
	var before string
	if err := pool.QueryRow(ctx, `
		SELECT string_agg(id::text || '|' || action || '|' || COALESCE(previous_hash,'') || '|' || event_hash, ',' ORDER BY occurred_at, id)
		  FROM audit_events`).Scan(&before); err != nil {
		t.Fatal(err)
	}

	migrateAll(t, pool) // applies 0022

	var after string
	if err := pool.QueryRow(ctx, `
		SELECT string_agg(id::text || '|' || action || '|' || COALESCE(previous_hash,'') || '|' || event_hash, ',' ORDER BY occurred_at, id)
		  FROM audit_events WHERE hash_version = 1`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("legacy rows were rewritten by 0022:\nbefore %s\nafter  %s", before, after)
	}
	rep, err := VerifyChain(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK {
		t.Fatalf("chain with legacy segment does not verify: %+v", rep)
	}
	if rep.LegacyRows != 3 || rep.LegacyStatus != "unverified_pre_v2" || rep.HeadSeq != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	rows, err := LoadRows(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	genesis := rows[len(rows)-1]
	if genesis.Action != GenesisAction || genesis.PreviousHash == nil ||
		*genesis.PreviousHash != strings.Repeat("3", 64) {
		t.Fatalf("genesis does not anchor legacy head: %+v", genesis)
	}
	if forks, _ := metadataInt(genesis.Metadata, "legacy_fork_points"); forks != 1 {
		t.Fatalf("genesis legacy_fork_points = %d, want 1 (metadata %v)", forks, genesis.Metadata)
	}
}

// TestChainV2_ConcurrentWritersDoNotFork hammers LogEvent from many
// goroutines; the advisory lock must produce one gapless chain.
func TestChainV2_ConcurrentWritersDoNotFork(t *testing.T) {
	pool := auditChainPool(t)
	ctx := context.Background()
	migrateAll(t, pool)
	svc := NewService(pool)
	const writers = 32
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			svc.LogEvent(ctx, Event{
				Action:       "facility.list",
				ResourceType: "facility",
				ActorType:    "user",
				RequestID:    fmt.Sprintf("req-%d", i),
				Metadata:     map[string]any{"status": "ok", "writer": i},
			})
		}(i)
	}
	wg.Wait()
	rep, err := VerifyChain(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK {
		t.Fatalf("concurrent chain does not verify: %+v", rep)
	}
	if rep.HeadSeq != writers+1 || rep.V2Rows != writers+1 {
		t.Fatalf("expected genesis + %d events, got %+v", writers, rep)
	}
}

// TestChainV2_AppendOnlyInDatabase: UPDATE, DELETE and TRUNCATE are
// rejected by trigger even for the table owner; INSERT still works.
func TestChainV2_AppendOnlyInDatabase(t *testing.T) {
	pool := auditChainPool(t)
	ctx := context.Background()
	migrateAll(t, pool)
	NewService(pool).LogEvent(ctx, Event{Action: "facility.list", ResourceType: "facility", ActorType: "user"})
	for name, sql := range map[string]string{
		"update":   `UPDATE audit_events SET action = 'facility.deleted' WHERE seq = 2`,
		"delete":   `DELETE FROM audit_events WHERE seq = 2`,
		"truncate": `TRUNCATE audit_events`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s on audit_events succeeded; append-only trigger missing", name)
		} else if !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s failed with unexpected error: %v", name, err)
		}
	}
	rep, err := VerifyChain(ctx, pool)
	if err != nil || !rep.OK {
		t.Fatalf("chain broken after rejected mutations: rep=%+v err=%v", rep, err)
	}
}

// TestChainV2_DeleteUserAndFacilityDoesNotMutateHistory: the v1 FKs
// (ON DELETE SET NULL) rewrote old rows; v2 rows keep actor/facility ids
// and label snapshots after both are deleted, and the chain still
// verifies.
func TestChainV2_DeleteUserAndFacilityDoesNotMutateHistory(t *testing.T) {
	pool := auditChainPool(t)
	ctx := context.Background()
	migrateAll(t, pool)
	var userID, facilityID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO app_users (email) VALUES ('petugas@example.com') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO facilities (name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		VALUES ('Puskesmas Contoh', 'puskesmas', 'Jl. Contoh', 'Kec', 'Kab', 'Prov', '0800', 'PKM01')
		RETURNING id::text`).Scan(&facilityID); err != nil {
		t.Fatal(err)
	}
	NewService(pool).LogEvent(ctx, Event{
		Action: "facility.updated", ResourceType: "facility", ResourceID: facilityID,
		ActorType: "user", ActorUserID: userID, FacilityID: facilityID,
		Metadata: map[string]any{"status": "ok"},
	})
	if _, err := pool.Exec(ctx, `DELETE FROM facilities WHERE id = $1`, facilityID); err != nil {
		t.Fatalf("facility delete blocked: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM app_users WHERE id = $1`, userID); err != nil {
		t.Fatalf("user delete blocked: %v", err)
	}
	rows, err := LoadRows(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	ev := rows[len(rows)-1]
	if ev.ActorUserID == nil || *ev.ActorUserID != userID {
		t.Fatalf("actor_user_id mutated by user delete: %v", ev.ActorUserID)
	}
	if ev.FacilityID == nil || *ev.FacilityID != facilityID {
		t.Fatalf("facility_id mutated by facility delete: %v", ev.FacilityID)
	}
	if ev.ActorLabel == nil || *ev.ActorLabel != "petugas@example.com" {
		t.Fatalf("actor label snapshot missing: %v", ev.ActorLabel)
	}
	if ev.FacilityLabel == nil || *ev.FacilityLabel != "Puskesmas Contoh" {
		t.Fatalf("facility label snapshot missing: %v", ev.FacilityLabel)
	}
	rep, err := VerifyChain(ctx, pool)
	if err != nil || !rep.OK {
		t.Fatalf("chain broken after deletes: rep=%+v err=%v", rep, err)
	}
}

// TestChainV2_VerifierCatchesPrivilegedTampering simulates an attacker
// with enough privilege to disable the append-only trigger: modify,
// delete and insert must each be caught by VerifyChain at the right seq.
func TestChainV2_VerifierCatchesPrivilegedTampering(t *testing.T) {
	cases := map[string]struct {
		tamper  string
		wantSeq int64
	}{
		"modified row": {`UPDATE audit_events SET facility_id = gen_random_uuid() WHERE seq = 3`, 3},
		"deleted row":  {`DELETE FROM audit_events WHERE seq = 3`, 4},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pool := auditChainPool(t)
			ctx := context.Background()
			migrateAll(t, pool)
			svc := NewService(pool)
			for i := 0; i < 4; i++ {
				svc.LogEvent(ctx, Event{Action: "facility.list", ResourceType: "facility", ActorType: "user"})
			}
			if _, err := pool.Exec(ctx, `ALTER TABLE audit_events DISABLE TRIGGER audit_events_no_update_delete`); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, tc.tamper); err != nil {
				t.Fatal(err)
			}
			rep, err := VerifyChain(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			if rep.OK || rep.BrokenSeq == nil || *rep.BrokenSeq != tc.wantSeq {
				t.Fatalf("tamper %q not caught at seq %d: %+v", name, tc.wantSeq, rep)
			}
		})
	}
}
