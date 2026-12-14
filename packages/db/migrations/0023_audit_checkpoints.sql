-- 0023_audit_checkpoints.sql
-- Fase 2 (segel node + checkpoint): signed checkpoints over the audit
-- chain head (docs/operations/node-seal.md).
--
-- Fase 1 (0022) made the chain internally verifiable, but the hash is
-- unkeyed: anyone with write access to the whole database can recompute
-- a self-consistent chain from genesis. A checkpoint binds the head
-- (head_seq + head_hash) to an Ed25519 node key that lives OUTSIDE the
-- database, so rewriting history at or before a checkpointed head
-- breaks the signature's statement. The checkpoint contains only the
-- head hash and node metadata — no audit content, no patient data.
--
-- This migration adds ONE append-only table:
--   * audit_checkpoints, written only by the audit-checkpoint CLI
--     (operator/cron), read by the public publication endpoints.
--   * checkpoint_seq is gapless, allocated by the writer under an
--     advisory lock (same discipline as audit_events.seq).
--   * prev_checkpoint_hash links each checkpoint to its predecessor, so
--     the checkpoint sequence is itself a chain: deleting or reordering
--     a published checkpoint breaks the next link.
--   * public_key snapshots the signer's public key so old checkpoints
--     stay verifiable after key rotation. The PRIVATE key is never in
--     the database.
--   * Append-only enforced like audit_events: trigger rejects
--     UPDATE/DELETE/TRUNCATE for every role including the owner, and the
--     privileges are revoked from PUBLIC. A superuser can disable the
--     trigger; that is what signature verification is for.
--
-- No permission keys, no grant changes, no audit action: checkpoint
-- creation is an operator CLI action, and the signed append-only row is
-- itself the record. Writing an audit_events row for it would move the
-- chain head the checkpoint just sealed and break cron idempotence.

CREATE TABLE IF NOT EXISTS audit_checkpoints (
  checkpoint_seq       BIGINT PRIMARY KEY,
  node_id              TEXT NOT NULL,
  kid                  TEXT NOT NULL,
  alg                  TEXT NOT NULL DEFAULT 'Ed25519',
  public_key           TEXT NOT NULL,
  head_seq             BIGINT NOT NULL,
  head_hash            TEXT NOT NULL,
  legacy_rows          INTEGER NOT NULL DEFAULT 0,
  legacy_status        TEXT NOT NULL DEFAULT 'none',
  prev_checkpoint_hash TEXT,
  checkpoint_hash      TEXT NOT NULL UNIQUE,
  signature            TEXT NOT NULL,
  created_at           TIMESTAMPTZ NOT NULL,
  CONSTRAINT audit_checkpoints_seq_chk CHECK (checkpoint_seq > 0),
  CONSTRAINT audit_checkpoints_head_seq_chk CHECK (head_seq >= 1),
  CONSTRAINT audit_checkpoints_alg_chk CHECK (alg = 'Ed25519'),
  CONSTRAINT audit_checkpoints_head_hash_chk
    CHECK (head_hash ~ '^[0-9a-f]{64}$'),
  CONSTRAINT audit_checkpoints_checkpoint_hash_chk
    CHECK (checkpoint_hash ~ '^[0-9a-f]{64}$'),
  CONSTRAINT audit_checkpoints_prev_hash_chk
    CHECK (prev_checkpoint_hash IS NULL
        OR prev_checkpoint_hash ~ '^[0-9a-f]{64}$'),
  CONSTRAINT audit_checkpoints_link_chk
    CHECK ((checkpoint_seq = 1 AND prev_checkpoint_hash IS NULL)
        OR (checkpoint_seq > 1 AND prev_checkpoint_hash IS NOT NULL)),
  CONSTRAINT audit_checkpoints_legacy_status_chk
    CHECK (legacy_status IN ('none', 'unverified_pre_v2')),
  CONSTRAINT audit_checkpoints_legacy_rows_chk CHECK (legacy_rows >= 0)
);

CREATE INDEX IF NOT EXISTS idx_audit_checkpoints_kid
  ON audit_checkpoints (kid);

-- Append-only enforcement (same pattern as audit_events in 0022).
CREATE OR REPLACE FUNCTION audit_checkpoints_append_only() RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION 'audit_checkpoints is append-only: % is not allowed', TG_OP
    USING ERRCODE = 'raise_exception';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS audit_checkpoints_no_update_delete ON audit_checkpoints;
CREATE TRIGGER audit_checkpoints_no_update_delete
  BEFORE UPDATE OR DELETE ON audit_checkpoints
  FOR EACH ROW EXECUTE FUNCTION audit_checkpoints_append_only();

DROP TRIGGER IF EXISTS audit_checkpoints_no_truncate ON audit_checkpoints;
CREATE TRIGGER audit_checkpoints_no_truncate
  BEFORE TRUNCATE ON audit_checkpoints
  FOR EACH STATEMENT EXECUTE FUNCTION audit_checkpoints_append_only();

REVOKE UPDATE, DELETE, TRUNCATE ON audit_checkpoints FROM PUBLIC;

COMMENT ON TABLE audit_checkpoints IS 'Fase 2 signed checkpoints over the audit chain head. Append-only; written by the audit-checkpoint CLI with a node key held outside the database. Contains only head hashes and node metadata — no audit content, no patient data. See docs/operations/node-seal.md.';
COMMENT ON COLUMN audit_checkpoints.checkpoint_seq IS 'Gapless checkpoint position (1 = first). Allocated by the writer under an advisory lock.';
COMMENT ON COLUMN audit_checkpoints.kid IS 'Signer key id: first 32 hex chars of SHA-256 over the raw Ed25519 public key. Derived from the key, never reassigned.';
COMMENT ON COLUMN audit_checkpoints.public_key IS 'Base64url raw Ed25519 public key snapshot of the signer, so checkpoints stay verifiable after rotation. Private keys never enter the database.';
COMMENT ON COLUMN audit_checkpoints.head_hash IS 'audit_events event_hash at head_seq at checkpoint time. Rewriting history at or before head_seq changes this and breaks the signature statement.';
COMMENT ON COLUMN audit_checkpoints.prev_checkpoint_hash IS 'checkpoint_hash of the previous checkpoint; NULL only for checkpoint_seq 1.';
COMMENT ON COLUMN audit_checkpoints.checkpoint_hash IS 'SHA-256 of the canonical checkpoint payload (docs/operations/node-seal.md).';
COMMENT ON COLUMN audit_checkpoints.signature IS 'Base64url Ed25519 signature over the canonical checkpoint payload.';
