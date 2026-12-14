package seal

// Checkpoint storage (migration 0023): audit_checkpoints is append-only
// in the database with the same trigger pattern as audit_events, and the
// checkpoint sequence is itself hash-linked (prev_checkpoint_hash), so
// deleting a published checkpoint breaks the next one's link even for a
// superuser who disables the trigger.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/audit"
)

// checkpointLockKey serialises checkpoint creation so two concurrent
// creators cannot both link to the same predecessor. Distinct from the
// audit writer lock (audit.chainLockKey): checkpoint creation reads the
// chain head, it does not write audit rows.
const checkpointLockKey int64 = 0x534947415043 // "SIGAPC"

// StoredCheckpoint is a checkpoint plus its storage position. Seq is the
// checkpoint sequence (1-based, gapless), not the audit head seq.
type StoredCheckpoint struct {
	Seq        int64
	Checkpoint Checkpoint
	PublicKey  string // base64url raw public key snapshot of the signer
}

// CreateCheckpoint verifies the audit chain, signs its head, and appends
// the checkpoint — atomically with respect to other checkpoint creators.
//
// Idempotent for cron: if the latest checkpoint already seals exactly
// this head (same head_seq, head_hash, kid and node), it is returned
// unchanged and nothing is inserted. A daily job on a quiet day therefore
// does not mint empty checkpoints, and a rerun after a crash is safe.
//
// A broken chain is refused: sealing an unverified head would sign a
// statement nobody checked. The error carries the verifier's reason.
func CreateCheckpoint(ctx context.Context, pool *pgxpool.Pool, priv ed25519.PrivateKey, nodeID string, now time.Time) (StoredCheckpoint, bool, error) {
	if nodeID == "" {
		return StoredCheckpoint{}, false, errors.New("seal: node_id is required (set SIGAP_NODE_ID)")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return StoredCheckpoint{}, false, fmt.Errorf("seal: begin checkpoint tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, checkpointLockKey); err != nil {
		return StoredCheckpoint{}, false, fmt.Errorf("seal: take checkpoint lock: %w", err)
	}

	// Verify inside the transaction so the head we sign is the head we
	// checked. LoadRows takes a pool; query through the tx instead by
	// replaying from a tx-scoped load.
	rows, err := loadAuditRowsTx(ctx, tx)
	if err != nil {
		return StoredCheckpoint{}, false, err
	}
	rep := audit.VerifyRows(rows)
	if !rep.OK {
		return StoredCheckpoint{}, false, fmt.Errorf("seal: refusing to checkpoint a broken audit chain: %s", rep.Reason)
	}

	pub := priv.Public().(ed25519.PublicKey)
	kid := KeyID(pub)

	latest, err := latestCheckpointTx(ctx, tx)
	if err != nil {
		return StoredCheckpoint{}, false, err
	}
	if latest != nil &&
		latest.Checkpoint.HeadSeq == rep.HeadSeq &&
		latest.Checkpoint.HeadHash == rep.HeadHash &&
		latest.Checkpoint.KID == kid &&
		latest.Checkpoint.NodeID == nodeID {
		if err := tx.Commit(ctx); err != nil {
			return StoredCheckpoint{}, false, fmt.Errorf("seal: commit checkpoint tx: %w", err)
		}
		return *latest, false, nil
	}

	var prevHash *string
	var nextSeq int64 = 1
	if latest != nil {
		h := latest.Checkpoint.CheckpointHash
		prevHash = &h
		nextSeq = latest.Seq + 1
		if rep.HeadSeq < latest.Checkpoint.HeadSeq {
			return StoredCheckpoint{}, false, fmt.Errorf(
				"seal: chain head seq %d is behind latest checkpoint head_seq %d (chain truncated or restored from an old backup); refusing to seal backwards",
				rep.HeadSeq, latest.Checkpoint.HeadSeq)
		}
	}

	cp := SignCheckpoint(priv, nodeID, rep.HeadSeq, rep.HeadHash, rep.LegacyRows, rep.LegacyStatus, prevHash, now)
	pubB64 := base64.RawURLEncoding.EncodeToString(pub)
	createdAt, _ := time.Parse("2006-01-02T15:04:05.000Z", cp.CreatedAt)
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_checkpoints
		  (checkpoint_seq, node_id, kid, alg, public_key, head_seq, head_hash,
		   legacy_rows, legacy_status, prev_checkpoint_hash, checkpoint_hash,
		   signature, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		nextSeq, cp.NodeID, cp.KID, cp.Alg, pubB64, cp.HeadSeq, cp.HeadHash,
		cp.LegacyRows, cp.LegacyStatus, cp.PrevCheckpointHash, cp.CheckpointHash,
		cp.Signature, createdAt); err != nil {
		return StoredCheckpoint{}, false, fmt.Errorf("seal: insert checkpoint: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return StoredCheckpoint{}, false, fmt.Errorf("seal: commit checkpoint tx: %w", err)
	}
	return StoredCheckpoint{Seq: nextSeq, Checkpoint: cp, PublicKey: pubB64}, true, nil
}

// loadAuditRowsTx is audit.LoadRows through a transaction. The audit
// package exposes only the pool form; duplicating the column list here
// keeps the checkpoint's verify-then-sign inside one transaction. The
// columns must stay in sync with audit.LoadRows.
func loadAuditRowsTx(ctx context.Context, tx pgx.Tx) ([]audit.Row, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text, COALESCE(seq, 0), hash_version, occurred_at, created_at,
		       actor_user_id::text, actor_type, actor_label, action, resource_type,
		       resource_id, facility_id::text, facility_label, request_id,
		       ip_hash, user_agent_hash, metadata, previous_hash, event_hash
		  FROM audit_events
		 ORDER BY hash_version, seq NULLS FIRST, occurred_at, id`)
	if err != nil {
		return nil, fmt.Errorf("seal: load audit rows: %w", err)
	}
	defer rows.Close()
	var out []audit.Row
	for rows.Next() {
		var r audit.Row
		var meta []byte
		if err := rows.Scan(&r.ID, &r.Seq, &r.HashVersion, &r.OccurredAt, &r.CreatedAt,
			&r.ActorUserID, &r.ActorType, &r.ActorLabel, &r.Action, &r.ResourceType,
			&r.ResourceID, &r.FacilityID, &r.FacilityLabel, &r.RequestID,
			&r.IPHash, &r.UserAgentHash, &meta, &r.PreviousHash, &r.EventHash); err != nil {
			return nil, fmt.Errorf("seal: scan audit row: %w", err)
		}
		r.Metadata = decodeMetadata(meta)
		out = append(out, r)
	}
	return out, rows.Err()
}

const checkpointColumns = `checkpoint_seq, node_id, kid, alg, public_key, head_seq, head_hash,
	legacy_rows, legacy_status, prev_checkpoint_hash, checkpoint_hash, signature, created_at`

func scanCheckpoint(rows pgx.Rows) (StoredCheckpoint, error) {
	var sc StoredCheckpoint
	var createdAt time.Time
	err := rows.Scan(&sc.Seq, &sc.Checkpoint.NodeID, &sc.Checkpoint.KID, &sc.Checkpoint.Alg,
		&sc.PublicKey, &sc.Checkpoint.HeadSeq, &sc.Checkpoint.HeadHash,
		&sc.Checkpoint.LegacyRows, &sc.Checkpoint.LegacyStatus,
		&sc.Checkpoint.PrevCheckpointHash, &sc.Checkpoint.CheckpointHash,
		&sc.Checkpoint.Signature, &createdAt)
	if err != nil {
		return sc, err
	}
	sc.Checkpoint.Version = CheckpointVersion
	sc.Checkpoint.Type = CheckpointType
	sc.Checkpoint.CreatedAt = canonicalTime(createdAt)
	return sc, nil
}

func latestCheckpointTx(ctx context.Context, tx pgx.Tx) (*StoredCheckpoint, error) {
	rows, err := tx.Query(ctx, `SELECT `+checkpointColumns+`
		FROM audit_checkpoints ORDER BY checkpoint_seq DESC LIMIT 1`)
	if err != nil {
		return nil, fmt.Errorf("seal: load latest checkpoint: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	sc, err := scanCheckpoint(rows)
	if err != nil {
		return nil, fmt.Errorf("seal: scan checkpoint: %w", err)
	}
	return &sc, nil
}

// ListCheckpoints returns checkpoints oldest-first. limit <= 0 means all;
// a positive limit returns the most recent `limit`, still oldest-first
// so linkage verification reads naturally.
func ListCheckpoints(ctx context.Context, pool *pgxpool.Pool, limit int) ([]StoredCheckpoint, error) {
	q := `SELECT ` + checkpointColumns + ` FROM audit_checkpoints ORDER BY checkpoint_seq`
	var args []any
	if limit > 0 {
		q = `SELECT ` + checkpointColumns + ` FROM (
			SELECT * FROM audit_checkpoints ORDER BY checkpoint_seq DESC LIMIT $1
		) recent ORDER BY checkpoint_seq`
		args = append(args, limit)
	}
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("seal: list checkpoints: %w", err)
	}
	defer rows.Close()
	var out []StoredCheckpoint
	for rows.Next() {
		sc, err := scanCheckpoint(rows)
		if err != nil {
			return nil, fmt.Errorf("seal: scan checkpoint: %w", err)
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// LatestCheckpoint returns the newest checkpoint, or nil when none exist.
func LatestCheckpoint(ctx context.Context, pool *pgxpool.Pool) (*StoredCheckpoint, error) {
	cps, err := ListCheckpoints(ctx, pool, 1)
	if err != nil || len(cps) == 0 {
		return nil, err
	}
	return &cps[0], nil
}

// KeysFromCheckpoints recovers the signer public keys recorded with the
// checkpoints themselves. This is what keeps old checkpoints verifiable
// after rotation even if the operator's key file only lists the current
// key: every checkpoint carries its signer's public key snapshot, and the
// kid derivation binds it. Status is "retired" for keys that no longer
// sign the latest checkpoint, "active" for the latest signer — an
// operator key file merged over this can still mark a key revoked.
func KeysFromCheckpoints(cps []StoredCheckpoint) KeySet {
	if len(cps) == 0 {
		return KeySet{}
	}
	latestKID := cps[len(cps)-1].Checkpoint.KID
	seen := map[string]bool{}
	var keys []PublicKey
	for _, sc := range cps {
		if seen[sc.Checkpoint.KID] {
			continue
		}
		seen[sc.Checkpoint.KID] = true
		raw, err := base64.RawURLEncoding.DecodeString(sc.PublicKey)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		status := "retired"
		if sc.Checkpoint.KID == latestKID {
			status = "active"
		}
		keys = append(keys, NewPublicKey(ed25519.PublicKey(raw), status, sc.Checkpoint.NodeID))
	}
	return KeySet{Keys: keys}
}

// decodeMetadata mirrors audit.LoadRows' metadata decoding (UseNumber so
// canonical hashing sees exact numbers).
func decodeMetadata(meta []byte) map[string]any {
	out := map[string]any{}
	if len(meta) == 0 {
		return out
	}
	dec := json.NewDecoder(bytes.NewReader(meta))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		// A metadata blob that does not decode cannot hash-verify; return
		// it empty and let VerifyRows report the mismatch rather than
		// masking it as a load error.
		return map[string]any{}
	}
	return out
}
