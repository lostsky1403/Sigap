package seal

// DB-backed checkpoint tests. Same harness shape as the audit chain DB
// tests: own database from DATABASE_URL, skip when unset.

import (
	"context"
	"crypto/ed25519"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/migrate"
)

func sealPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	adminURL := os.Getenv("DATABASE_URL")
	if adminURL == "" {
		t.Skip("DATABASE_URL not set; skipping seal DB test")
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
	name := "sigap_seal_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:20]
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
	dir, err := migrate.MigrateDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Run(context.Background(), pool, dir); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return pool
}

func writeAuditRow(t *testing.T, pool *pgxpool.Pool, action string) {
	t.Helper()
	svc := audit.NewService(pool)
	svc.LogEvent(context.Background(), audit.Event{
		ActorType:    "system",
		Action:       action,
		ResourceType: "test",
		Metadata:     map[string]any{"probe": true},
	})
}

// TestCreateCheckpoint_Lifecycle proves: checkpoint over genesis, cron
// idempotence on an unchanged head, a second checkpoint after new audit
// activity linking to the first, rotation to a new key, append-only
// enforcement, and full offline-style verification of the stored set.
func TestCreateCheckpoint_Lifecycle(t *testing.T) {
	pool := sealPool(t)
	ctx := context.Background()
	keyA := fixedKey(0x21)
	keyB := fixedKey(0x22)
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	cp1, created, err := CreateCheckpoint(ctx, pool, keyA, "node-test", now)
	if err != nil {
		t.Fatalf("create checkpoint 1: %v", err)
	}
	if !created || cp1.Seq != 1 || cp1.Checkpoint.HeadSeq != 1 {
		t.Fatalf("checkpoint 1 = seq %d head_seq %d created %v, want 1/1/true",
			cp1.Seq, cp1.Checkpoint.HeadSeq, created)
	}
	if cp1.Checkpoint.PrevCheckpointHash != nil {
		t.Fatal("first checkpoint must have null prev_checkpoint_hash")
	}

	// Cron rerun on an unchanged head: same checkpoint, nothing inserted.
	again, created, err := CreateCheckpoint(ctx, pool, keyA, "node-test", now.Add(time.Hour))
	if err != nil {
		t.Fatalf("idempotent rerun: %v", err)
	}
	if created || again.Checkpoint.CheckpointHash != cp1.Checkpoint.CheckpointHash {
		t.Fatal("rerun on unchanged head must return the existing checkpoint")
	}

	// New audit activity moves the head; next checkpoint links back.
	writeAuditRow(t, pool, "facility.created")
	cp2, created, err := CreateCheckpoint(ctx, pool, keyA, "node-test", now.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("create checkpoint 2: %v", err)
	}
	if !created || cp2.Seq != 2 || cp2.Checkpoint.HeadSeq != 2 {
		t.Fatalf("checkpoint 2 = seq %d head_seq %d created %v, want 2/2/true",
			cp2.Seq, cp2.Checkpoint.HeadSeq, created)
	}
	if cp2.Checkpoint.PrevCheckpointHash == nil ||
		*cp2.Checkpoint.PrevCheckpointHash != cp1.Checkpoint.CheckpointHash {
		t.Fatal("checkpoint 2 does not link to checkpoint 1")
	}

	// Rotation: key B signs the next checkpoint; key A checkpoints must
	// still verify from the keys recovered out of the stored rows.
	writeAuditRow(t, pool, "facility.updated")
	cp3, created, err := CreateCheckpoint(ctx, pool, keyB, "node-test", now.Add(48*time.Hour))
	if err != nil {
		t.Fatalf("create checkpoint 3 after rotation: %v", err)
	}
	if !created || cp3.Checkpoint.KID != KeyID(keyB.Public().(ed25519.PublicKey)) {
		t.Fatal("checkpoint 3 was not signed by the rotated key")
	}

	stored, err := ListCheckpoints(ctx, pool, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 3 {
		t.Fatalf("stored checkpoints = %d, want 3", len(stored))
	}
	keys := KeysFromCheckpoints(stored)
	if len(keys.Keys) != 2 {
		t.Fatalf("recovered keys = %d, want 2 (retired A + active B)", len(keys.Keys))
	}
	var cps []Checkpoint
	for _, sc := range stored {
		cps = append(cps, sc.Checkpoint)
		if err := sc.Checkpoint.VerifySignature(keys); err != nil {
			t.Fatalf("stored checkpoint seq %d does not verify: %v", sc.Seq, err)
		}
	}
	if err := VerifyCheckpointChain(cps); err != nil {
		t.Fatalf("stored checkpoint chain does not link: %v", err)
	}
	// Key A must read retired, key B active.
	if k, _ := keys.Find(KeyID(keyA.Public().(ed25519.PublicKey))); k.Status != "retired" {
		t.Fatalf("rotated-away key status = %q, want retired", k.Status)
	}
	if k, _ := keys.Find(KeyID(keyB.Public().(ed25519.PublicKey))); k.Status != "active" {
		t.Fatalf("current key status = %q, want active", k.Status)
	}

	// Append-only: UPDATE and DELETE are rejected by the database.
	if _, err := pool.Exec(ctx, `UPDATE audit_checkpoints SET head_hash = $1 WHERE checkpoint_seq = 1`,
		strings.Repeat("f", 64)); err == nil {
		t.Fatal("UPDATE on audit_checkpoints must be rejected")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM audit_checkpoints WHERE checkpoint_seq = 1`); err == nil {
		t.Fatal("DELETE on audit_checkpoints must be rejected")
	}
}

// TestCreateCheckpoint_RefusesBrokenChain: a checkpoint must never seal
// a head nobody verified. Tamper with an audit row (trigger disabled,
// simulating a privileged attacker) and creation must refuse.
func TestCreateCheckpoint_RefusesBrokenChain(t *testing.T) {
	pool := sealPool(t)
	ctx := context.Background()
	writeAuditRow(t, pool, "facility.created")
	if _, err := pool.Exec(ctx, `ALTER TABLE audit_events DISABLE TRIGGER audit_events_no_update_delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE audit_events SET action = 'facility.deleted' WHERE seq = 2`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateCheckpoint(ctx, pool, fixedKey(0x23), "node-test", time.Now()); err == nil {
		t.Fatal("checkpoint over a broken chain must be refused")
	} else if !strings.Contains(err.Error(), "broken audit chain") {
		t.Fatalf("refusal must name the broken chain, got: %v", err)
	}
}
