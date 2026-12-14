-- 0022_audit_chain_v2.sql
-- Fase 1 (rantai audit terverifikasi): make the audit hash chain actually
-- verifiable, without rewriting history.
--
-- What was wrong with v1 (0004 + the old writer):
--   * event_hash covered only some columns — facility_id, request_id,
--     ip_hash, user_agent_hash and the row id sat outside the digest and
--     could be edited without breaking anything.
--   * previous_hash was read with no lock and no sequence number, so
--     concurrent writers could fork the chain (two rows, same parent).
--   * actor_user_id / facility_id were FKs ON DELETE SET NULL: deleting a
--     user or facility MUTATED old audit rows.
--   * Nothing enforced append-only in the database, and no verifier
--     existed anywhere.
--
-- What this migration does:
--   1. Adds seq (gapless monotonic position, allocated by the writer under
--      an advisory lock), hash_version, and actor_label / facility_label
--      snapshots. Legacy rows keep seq NULL and hash_version 1: they are
--      NOT backfilled, rehashed, or otherwise rewritten. Their content is
--      exactly what v1 wrote.
--   2. Appends ONE genesis row (seq 1, action 'audit.chain.genesis',
--      hash_version 2) that commits, inside the v2 chain, to the state of
--      the legacy segment at migration time: how many legacy rows exist,
--      the legacy head hash, fork/null statistics, and the explicit
--      status 'unverified_pre_v2'. Deleting or adding a legacy row after
--      this point breaks verification against that commitment. The
--      legacy segment itself stays unverified — v1 cannot be made honest
--      retroactively, and this migration does not pretend otherwise.
--   3. Drops the two mutating FKs. actor_user_id / facility_id become
--      plain UUID columns; the label snapshots keep the record readable
--      after the user/facility is gone. (ON DELETE RESTRICT was rejected:
--      facility hard-delete of a mistakenly created facility is a real
--      flow, and every facility has a facility.created audit row, so
--      RESTRICT would make deletion impossible. Dropping the FK keeps
--      delete working and history immutable; referential integrity of
--      new rows is the writer's job, as it already was for dev actors.)
--   4. Enforces append-only in the database: a trigger rejects UPDATE,
--      DELETE and TRUNCATE on audit_events for every role including the
--      table owner (a superuser can still disable the trigger — that is
--      what the verifier and, in Fase 2, keyed sealing/anchoring are
--      for). UPDATE/DELETE are also revoked from PUBLIC.
--   5. CHECKs pin the shape: v1 rows have no seq, v2 rows always have
--      seq + event_hash, and seq > 1 always links previous_hash.
--
-- The genesis event_hash is computed here in SQL over the exact canonical
-- payload the Go verifier recomputes (docs/operations/audit-chain.md):
-- fixed key order, explicit nulls, metadata keys sorted, millisecond UTC
-- timestamps. All interpolated values are migration-controlled (uuid,
-- hex hash, integers, fixed strings), so no JSON escaping is needed.
-- sha256(bytea) is core PostgreSQL (11+), no pgcrypto required.
--
-- Deploy note: apply with the migrator one-off BEFORE starting an API
-- build that contains the v2 writer, and do not leave the old API writing
-- afterwards — old-writer rows land as hash_version 1 after genesis and
-- the verifier will (correctly) flag the legacy count change.

ALTER TABLE audit_events
  ADD COLUMN IF NOT EXISTS seq BIGINT,
  ADD COLUMN IF NOT EXISTS hash_version SMALLINT NOT NULL DEFAULT 1,
  ADD COLUMN IF NOT EXISTS actor_label TEXT,
  ADD COLUMN IF NOT EXISTS facility_label TEXT;

-- Genesis: commit to the legacy segment exactly as found. Runs before the
-- append-only trigger exists; the INSERT itself would be allowed anyway.
DO $$
DECLARE
  legacy_rows   BIGINT;
  legacy_head   TEXT;
  legacy_nulls  BIGINT;
  legacy_forks  BIGINT;
  genesis_id    UUID := gen_random_uuid();
  genesis_at    TIMESTAMPTZ := date_trunc('milliseconds', clock_timestamp());
  genesis_at_s  TEXT;
  meta_json     TEXT;
  payload       TEXT;
BEGIN
  IF EXISTS (SELECT 1 FROM audit_events WHERE hash_version = 2) THEN
    RAISE NOTICE 'audit chain v2 genesis already present, skipping';
    RETURN;
  END IF;

  SELECT count(*),
         count(*) FILTER (WHERE previous_hash IS NULL)
    INTO legacy_rows, legacy_nulls
    FROM audit_events;

  SELECT event_hash INTO legacy_head
    FROM audit_events
   ORDER BY occurred_at DESC, id DESC
   LIMIT 1;

  SELECT count(*) INTO legacy_forks
    FROM (SELECT previous_hash
            FROM audit_events
           WHERE previous_hash IS NOT NULL
           GROUP BY previous_hash
          HAVING count(*) > 1) forked;

  genesis_at_s := to_char(genesis_at AT TIME ZONE 'UTC',
                          'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"');

  -- Canonical metadata: keys sorted bytewise, numbers minimal, exactly
  -- what audit.writeCanonicalJSON produces for the same map.
  meta_json := '{"chain_version":2'
    || ',"genesis_reason":"migration_0022"'
    || ',"legacy_fork_points":' || legacy_forks
    || ',"legacy_head_hash":' || CASE WHEN legacy_head IS NULL THEN 'null'
                                      ELSE '"' || legacy_head || '"' END
    || ',"legacy_previous_hash_nulls":' || legacy_nulls
    || ',"legacy_rows":' || legacy_rows
    || ',"legacy_status":"' || CASE WHEN legacy_rows = 0 THEN 'none'
                                    ELSE 'unverified_pre_v2' END || '"}';

  -- Canonical v2 payload: fixed key order, explicit nulls (see
  -- audit.CanonicalPayloadV2). Genesis actor/facility/request/ip/ua and
  -- both labels are null; previous_hash is the legacy head anchor.
  payload := '{"v":2,"seq":1'
    || ',"id":"' || genesis_id::text || '"'
    || ',"occurred_at":"' || genesis_at_s || '"'
    || ',"created_at":"' || genesis_at_s || '"'
    || ',"actor_type":"system"'
    || ',"actor_user_id":null'
    || ',"actor_label":null'
    || ',"action":"audit.chain.genesis"'
    || ',"resource_type":"audit"'
    || ',"resource_id":null'
    || ',"facility_id":null'
    || ',"facility_label":null'
    || ',"request_id":null'
    || ',"ip_hash":null'
    || ',"user_agent_hash":null'
    || ',"metadata":' || meta_json
    || ',"previous_hash":' || CASE WHEN legacy_head IS NULL THEN 'null'
                                   ELSE '"' || legacy_head || '"' END
    || '}';

  INSERT INTO audit_events
    (id, seq, hash_version, occurred_at, created_at, actor_type,
     actor_user_id, actor_label, action, resource_type, resource_id,
     facility_id, facility_label, request_id, ip_hash, user_agent_hash,
     metadata, previous_hash, event_hash)
  VALUES
    (genesis_id, 1, 2, genesis_at, genesis_at, 'system',
     NULL, NULL, 'audit.chain.genesis', 'audit', NULL,
     NULL, NULL, NULL, NULL, NULL,
     meta_json::jsonb, legacy_head,
     encode(sha256(convert_to(payload, 'UTF8')), 'hex'));
END $$;

-- Drop the mutating FKs (whatever they are named in this database).
DO $$
DECLARE
  fk RECORD;
BEGIN
  FOR fk IN
    SELECT conname
      FROM pg_constraint
     WHERE conrelid = 'audit_events'::regclass
       AND contype = 'f'
  LOOP
    EXECUTE format('ALTER TABLE audit_events DROP CONSTRAINT %I', fk.conname);
  END LOOP;
END $$;

-- Shape invariants.
ALTER TABLE audit_events
  ADD CONSTRAINT audit_events_hash_version_chk
    CHECK (hash_version IN (1, 2)),
  ADD CONSTRAINT audit_events_seq_shape_chk
    CHECK ((hash_version = 1 AND seq IS NULL)
        OR (hash_version = 2 AND seq IS NOT NULL AND seq > 0
            AND event_hash IS NOT NULL
            AND (seq = 1 OR previous_hash IS NOT NULL)));

CREATE UNIQUE INDEX IF NOT EXISTS idx_audit_events_seq_unique
  ON audit_events (seq) WHERE seq IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_audit_events_hash_version_seq
  ON audit_events (hash_version, seq);

-- Append-only enforcement.
CREATE OR REPLACE FUNCTION audit_events_append_only() RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION 'audit_events is append-only: % is not allowed', TG_OP
    USING ERRCODE = 'raise_exception';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS audit_events_no_update_delete ON audit_events;
CREATE TRIGGER audit_events_no_update_delete
  BEFORE UPDATE OR DELETE ON audit_events
  FOR EACH ROW EXECUTE FUNCTION audit_events_append_only();

DROP TRIGGER IF EXISTS audit_events_no_truncate ON audit_events;
CREATE TRIGGER audit_events_no_truncate
  BEFORE TRUNCATE ON audit_events
  FOR EACH STATEMENT EXECUTE FUNCTION audit_events_append_only();

REVOKE UPDATE, DELETE, TRUNCATE ON audit_events FROM PUBLIC;

COMMENT ON COLUMN audit_events.seq IS 'Gapless monotonic position in the v2 chain (1 = genesis). NULL for pre-0022 legacy rows, which are never rewritten.';
COMMENT ON COLUMN audit_events.hash_version IS '1 = legacy pre-0022 digest (partial columns, unverified segment). 2 = full-row canonical digest, see docs/operations/audit-chain.md.';
COMMENT ON COLUMN audit_events.actor_label IS 'Actor snapshot at write time (app_users.email or raw dev id). No FK: deleting a user never mutates audit history.';
COMMENT ON COLUMN audit_events.facility_label IS 'Facility name snapshot at write time. No FK: deleting a facility never mutates audit history.';
COMMENT ON COLUMN audit_events.previous_hash IS 'v2: event_hash of seq-1; genesis (seq 1) anchors the legacy head hash. v1: best-effort, may fork.';
COMMENT ON COLUMN audit_events.event_hash IS 'v2: SHA-256 of the canonical payload covering every stored column. v1: legacy partial digest.';
