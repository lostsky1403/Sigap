# Audit chain v2 — format, genesis, verifier, retention

Fase 1 of the decentralisation design (hash-chained audit trail that can
actually be verified). Migration `0022_audit_chain_v2.sql`, writer in
`apps/api/internal/audit/`, verifier in the same package plus
`apps/api/cmd/audit-verify`.

## What v1 got wrong

- `event_hash` covered only some columns. `facility_id`, `request_id`,
  `ip_hash`, `user_agent_hash` and the row `id` were outside the digest.
- `previous_hash` was read without a lock and there was no sequence
  number, so concurrent writers could fork the chain.
- `actor_user_id` / `facility_id` were `ON DELETE SET NULL` foreign keys:
  deleting a user or facility mutated old audit rows.
- Append-only was a comment, not a database property. No verifier existed.

## v2 mechanics

- One chain per instance. Writers serialise on
  `pg_advisory_xact_lock` inside the audit transaction and allocate
  `seq = MAX(seq)+1` under that lock. `seq` is gapless by construction —
  deliberately not a PostgreSQL sequence, whose rollback gaps would make
  "missing seq" ambiguous. A unique index on `seq` is the backstop.
- `previous_hash` is the `event_hash` of `seq-1`.
- `audit_events` is append-only in the database: triggers reject
  `UPDATE`, `DELETE` and `TRUNCATE` for every role including the owner,
  and the privileges are revoked from `PUBLIC`. A superuser can disable
  the trigger; that is what the verifier (and Fase 2 sealing/anchoring)
  is for.
- There are no foreign keys on `audit_events`. `actor_user_id` and
  `facility_id` are plain UUID columns, and `actor_label` /
  `facility_label` snapshot the email / facility name at write time, so
  deleting a user or facility neither mutates history nor erases who the
  record was about. (`ON DELETE RESTRICT` was rejected: hard-deleting a
  mistakenly created facility is a supported flow, and every facility
  has a `facility.created` audit row.)
- The write is synchronous (the caller blocks until the audit row
  commits) but still best-effort relative to the business mutation:
  handlers call `LogEvent` beside/after the mutation, not inside its
  transaction, so a database failure in between loses the event while
  the mutation stands. `LogEventTx` exists for callers that hold a
  transaction; threading it through every call site is follow-up work,
  not silently claimed here.

## Canonical hash format (for third-party reimplementation)

`event_hash = SHA-256(canonical_payload)` as lowercase hex. The payload
is a JSON object with keys in exactly this order, no whitespace, nulls
explicit:

```
{"v":2,"seq":N,"id":"<uuid>","occurred_at":"<ts>","created_at":"<ts>",
 "actor_type":"...","actor_user_id":<uuid|null>,"actor_label":<str|null>,
 "action":"...","resource_type":"...","resource_id":<str|null>,
 "facility_id":<uuid|null>,"facility_label":<str|null>,
 "request_id":<str|null>,"ip_hash":<hex|null>,
 "user_agent_hash":<hex|null>,"metadata":{...},
 "previous_hash":<hex|null>}
```

- Every stored column is covered except `event_hash` itself.
  `hash_version` is the `"v":2` field.
- Timestamps are UTC with millisecond precision:
  `2026-12-14T08:00:01.000Z`. Writers truncate to milliseconds before
  hashing and storing, so the stored `TIMESTAMPTZ` renders back to the
  exact hashed string.
- `metadata` is canonical JSON: object keys sorted bytewise at every
  depth, no whitespace, strings escaped only for `"`, `\` and control
  characters (non-ASCII stays raw UTF-8), numbers in minimal decimal
  form (`2`, `2.0` and `2e0` are the same bytes; JSONB may respell
  numbers and reorder keys, the hash must not care).
- `TestHashRowV2_Vector` in `apps/api/internal/audit/chain_test.go` pins
  a full payload byte-for-byte. If your reimplementation disagrees with
  that vector, it is not verifying the same chain.

The hash is **unkeyed**. Anyone with write access to the whole database
can recompute a self-consistent chain from genesis. v2 makes partial
edits, deletions, insertions and forks evident, and makes the head hash
worth copying somewhere the database operator cannot rewrite. Keyed
node sealing and signed checkpoints are Fase 2 — see
[node-seal.md](node-seal.md). External anchoring beyond simple
publication (RFC 3161 / PSrE) is a later step; do not claim it yet.

## Genesis and the legacy segment

Rows written before 0022 keep `hash_version = 1` and `seq NULL`. They are
not backfilled or rehashed. Migration 0022 appends one genesis row
(`seq 1`, action `audit.chain.genesis`) whose metadata commits to the
legacy segment as found:

```json
{"chain_version":2,"genesis_reason":"migration_0022",
 "legacy_fork_points":0,"legacy_head_hash":"<hex|null>",
 "legacy_previous_hash_nulls":N,"legacy_rows":N,
 "legacy_status":"unverified_pre_v2"}
```

(`legacy_status` is `"none"` when the table was empty.) The genesis
row's `previous_hash` anchors the legacy head hash — the newest legacy
row by `(occurred_at, id)`. Adding or deleting a legacy row after
migration breaks verification against this commitment.

The legacy segment is **unverified history** and must be described that
way to operators and auditors. v1 cannot be made honest retroactively.

## Verifier

```sh
# Live table (schedule this, alert on exit 1):
DATABASE_URL=... go run ./cmd/audit-verify

# Export for offline / third-party verification:
DATABASE_URL=... go run ./cmd/audit-verify -export > audit-export.jsonl
go run ./cmd/audit-verify -file audit-export.jsonl
```

Exit codes: `0` verified, `1` broken (first broken `seq` and reason are
printed), `2` usage/connection error. The verifier checks the legacy
count/head commitment, genesis at seq 1, gapless `seq`, `previous_hash`
linkage, and recomputes every v2 `event_hash` from the stored columns.
It catches modified, deleted, inserted and forked rows. Record the
printed `head_seq`/`head_hash` outside the database on each scheduled
run; a later run whose head does not extend the recorded one is the
alarm that matters.

Suggested schedule: daily, after the backup job, output appended to the
ops log. Wiring that cron on production is a deploy-time decision, not
part of the migration. With Fase 2, `audit-verify` also accepts
`-checkpoints cps.jsonl -keys keys.json` to verify signed checkpoints
against the chain (live or `-file` export); see node-seal.md.

## Retention

Audit rows tied to a visit follow the medical-record retention duty
(≥25 years from last visit, Permenkes 24/2022 art. 39) once SIGAP holds
real facility data. No purge mechanism exists yet, and none may be added
without a verified cold archive of the segment being removed plus a
chain checkpoint that keeps the remaining segment verifiable. Purely
operational rows (`*.list`, `authz.denied`) may get a shorter written
retention later; until that decision exists, everything is kept.

## Deploy order for 0022

The API does not auto-migrate. For the release carrying this change:

1. Take the scheduled/manual backup first (next suffix in sequence).
2. Run the migrator one-off (schema 21 → 22) **before** starting the new
   API build, and do not leave the old API writing afterwards: old-writer
   rows land as `hash_version = 1` after genesis and the verifier will
   correctly flag the legacy count change.
3. Start the new API, then run `audit-verify` against production and
   record the head seq/hash in the ops log.
