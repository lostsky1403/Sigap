# Fix: facility DELETE guard counted audit history + denied-path self-block (DEFECT 3)

Branch: `fix/facility-delete-guard` (base `08a639d5`, P-19 live, schema 20)
Worktree: `~/workspace/sigap-worktrees/d3-delete-guard`

## What

Two defects in the facility lifecycle path, both proven against the
8 Dec 2026 production browser test + server-side diagnosis
(`~/workspace/sigap-2fa-browser-test-20261208.md`):

1. **The delete guard could never let any facility be deleted.**
   `describeBlockingChildren` counted `audit_events`, and every facility
   ever created carries its own `facility.created` row — so DELETE always
   answered 409 "masih memiliki 1 riwayat audit". Each refused attempt
   logged one more audit row, so the count only grew (FTB: 1 → 3).
   The guard also counted `notification_outbox` rows and
   `daily_queue_counters` (neither is child data that needs the facility)
   and counted revoked/soft-deleted role grants as live access.
2. **The denied path self-blocked on its own row lock — and took every
   later DELETE/deactivate on the facility down with it.** `DeleteFacility`
   held `SELECT ... FOR UPDATE` on the facility row while `logAccess`
   inserted an `audit_events` row whose `facility_id` FK needs
   `FOR KEY SHARE` on that same row. `FOR KEY SHARE` conflicts with the
   held `FOR UPDATE` lock, so the audit insert blocked until the request
   context was cancelled — but the transaction only ends when the handler
   returns, and the handler only returns after logging. The stuck
   transaction held the row lock, so the next DELETE's `FOR UPDATE`
   waited out its 10 s timeout (the production DELETE #2 500), and a
   deactivate `UPDATE` on the same row waited the same way. On top of
   that, `writeError`/`writeJSON` never flushed, so a small response sat
   in net/http's buffer until the handler returned — a slow audit write
   delayed the already-computed 200/409 past the browser's patience,
   which is what the UI showed as "menggantung" (dialog never closed,
   no toast).

## Why

- `audit_events.facility_id` is `ON DELETE SET NULL` (migration 0004):
  deleting a facility detaches its audit rows; the rows and their hash
  chain survive intact. Audit is append-only history, not child data
  that needs the facility to keep existing. The old comment claimed the
  opposite ("a facility with an audit trail is history, not a mistake")
  — but a facility created by mistake still has its `facility.created`
  row, so that reading made DELETE unusable for every facility.
- Same `ON DELETE SET NULL` reasoning for `notification_outbox`
  (migration 0006): delivery records survive the delete; the facility
  link is context.
- `daily_queue_counters` is derived sequence state written in the same
  transaction as the queue ticket it counts (queue-engine); it carries
  no patient data and is regenerable. The tickets themselves already
  block via `queue_tickets`.
- `user_roles` is now counted only for live grants (`status = 'active'
  AND deleted_at IS NULL`, the same predicate facility-scope resolution
  uses, migration 0009). A revoked or soft-deleted grant is a dead
  assignment; a live grant still blocks because deleting would silently
  revoke a staff member's access.
- Still blocking, unchanged: appointments, queue_tickets,
  practitioner_schedules, service_units, practitioners, medical_records
  — patient history and the operational records it hangs from, whose
  `ON DELETE CASCADE` keys would silently destroy it (or `RESTRICT`
  keys would fail the statement).

## How

`apps/api/internal/handler/admin.go`
- `facilityChildCounts`: dropped `auditEvents`, `notifications`,
  `counters`; `roleGrants` is now live grants only. The struct comment
  documents the reason for every counted table and every excluded one.
- `describeBlockingChildren`: no longer names audit history; role grants
  are named "penugasan peran aktif" so the 409 stays honest about what
  actually blocks it.
- `DeleteFacility`: the guard transaction is explicitly rolled back
  (`endTx`) BEFORE any audit logging or response write on every
  post-`BEGIN` exit path (lock error, counts error, denied, delete
  error, zero rows); the deferred rollback stays as a backstop. The
  success path commits first (as before) and now logs the delete with a
  NULL `facility_id` — the facility row is already gone, so referencing
  it would fail the FK and silently drop the record of the delete
  itself; the id travels in the audit detail instead.
- Doc comments on the guard and on `DeleteFacility` record the lock
  interaction so the next reader does not reintroduce it.

`apps/api/internal/handler/queue.go`
- `writeError`/`writeJSON` now flush the response immediately
  (`flushResponse` helper, no-op when the writer cannot flush). The
  audit write after the response can no longer hold an already-computed
  answer hostage. No handler writes to the response after calling these
  helpers, and no `ResponseWriter` wrapper sits between the handlers
  and net/http (`enableCORS` passes the writer through), so the flush
  reaches the client.

`apps/api/internal/handler/admin_facility_lifecycle_test.go`
- Removed the "audit row" case from `TestFacilityLifecycle_DeleteBlocked`
  (it encoded the bug: 409 for audit-only) and updated
  `TestDescribeBlockingChildren` to the new message wording.

`apps/api/internal/handler/admin_facility_delete_guard_test.go` (new)
- Wires a REAL audit service (the existing `scopedHandler` does not —
  with audit disabled `logAccess` is a no-op and neither the guard bug
  nor the lock interaction is exercised at all).
- `TestFacilityDeleteGuard_AuditOnlyDeletes` — the FTB case: facility
  with only audit rows deletes with 200; the audit rows survive with
  `facility_id` SET NULL, `event_hash` byte-identical, `previous_hash`
  chain still linked; the delete's own audit record survives too.
- `TestFacilityDeleteGuard_ActiveAppointmentStillBlocked` — facility
  with an active appointment still gets 409 naming "janji temu" +
  "Nonaktifkan", row standing, and the 409 actually returns.
- `TestFacilityDeleteGuard_NonBlockingChildren` — pending notification,
  daily counter, inactive grant, soft-deleted grant each delete with 200.
- `TestFacilityDeleteGuard_DeactivateEmptyIdempotent` — deactivate an
  empty facility: 200 + `is_active=false`, twice.

## Evidence

Local throwaway Postgres (pgdata-p09), schema 0020 via `ci-migrate`
(all migrations up to date).

Negative controls, pre-fix code:
- `TestFacilityLifecycle_DeleteBlocked/audit_row` PASSED pre-fix (409
  for an audit-only facility) — the bug, green.
- `TestFacilityDeleteGuard_ActiveAppointmentStillBlocked` pre-fix hung
  until the 60 s `go test` timeout; the goroutine dump shows the test
  stuck in `audit.(*Service).LogEvent` → `AdminHandler.logAccess` →
  `DeleteFacility` (denied path) — the self-block, reproduced in the
  real code path.
- Lock semantics proven directly against Postgres: while one session
  holds `SELECT ... FOR UPDATE` on a facility row, an `INSERT INTO
  audit_events (facility_id, ...)` is cancelled by `statement_timeout`
  with `while locking tuple ... FOR KEY SHARE OF x`, and an `UPDATE
  facilities SET is_active=false` blocks the same way.

Post-fix (isolated DB `sigap_d3` on the same server — the shared
`sigap_ci` `test_scope` schema was colliding with a sibling agent's
concurrent suite run; same migrations, same server):
- `TestFacilityDeleteGuard_*` (4 tests): PASS.
- `TestFacilityLifecycle_*` + `TestDescribeBlockingChildren`: PASS.
- `go vet ./...`: clean. `gofmt`: clean on all touched files (5
  pre-existing unformatted test files elsewhere in the package were
  left untouched).
- Full suite `go test ./... -timeout 25m`: see Checklist below.

## What this does NOT fix (dependency on defect 2)

- **Pool size and web-chain timeouts are defect 2's scope, untouched
  here.** The pool is still pgxpool default (4 connections on the
  2-vCPU VPS); the SvelteKit `/api/v1/*` proxy fetch and browser
  `apiFetch` still have no timeout. After this fix a slow audit write
  no longer delays the response (flush) and no longer holds a row lock
  (rollback-before-log), but a pool-exhausted audit write can still
  linger server-side after the response is sent, and a genuinely
  contended `FOR UPDATE` still waits up to the handler's 10 s context
  timeout before answering 500. If defect 2 lands first, re-run the
  D3 tests against its branch; if this lands first, defect 2's pool +
  timeout work stays necessary and independent — no overlapping files.
- **The DELETE #2 lock holder was never identified from production
  evidence** (`log_lock_waits` off, no `pg_stat_statements`, no
  historical `pg_stat_activity` snapshot). The stuck denied-path
  transaction proven here is the most plausible holder — it held
  `FOR UPDATE` on exactly the FTB row and unblocked only when the
  browser closed the page (matching the 13:52:02 `context canceled`
  audit WARN) — but that is an inference, not a production proof.
  If the hang recurs after this lands, enabling `log_lock_waits` +
  `log_min_duration_statement` on Postgres (diagnosis follow-up #3)
  is the way to catch the next holder.
- **Not-found audit rows for never-existent ids are still dropped.**
  `logAccess` with a `facility_id` that does not exist fails the FK
  and only logs a WARN (pre-existing, all handlers). The delete
  success path is fixed here because it always hits that case; the
  404/400 paths are a separate small follow-up, not this defect.

## How to verify

1. Merge this branch, deploy the api to staging/scratch
   (`/home/fikri/sigap-d3-scratch` — NOT run yet; needs a go-ahead).
2. Scratch E2E (needs go-ahead; not run): create a test facility, then
   DELETE it via the admin UI — expect 200 and the row gone, with its
   audit rows still listed under Audit (facility filter empty).
   Then create a facility + service unit + schedule + appointment and
   DELETE it — expect 409 naming "janji temu" and the operator
   directed to deactivate. Then deactivate an empty facility twice —
   expect 200 both times.
3. Production FTB (`b0463f3b-8c31-4247-90f3-672e9bafddb2`) is still
   standing with its 3 audit rows — after this ships, its DELETE via
   the UI should succeed; verify its audit rows survive with
   `facility_id` NULL. Do NOT delete FTB by hand from the DB, and do
   NOT touch 2FA (still off by Fikri's order, separate concern).

## Risk

- Low. No migration, no schema change, no new dependency. Behaviour
  changes are: DELETE now succeeds for facilities whose only related
  rows are audit/notification/counter/revoked-grant rows (previously
  always 409); the 409 message no longer mentions audit history and
  names live role grants as "penugasan peran aktif"; every JSON
  response from the api is now flushed immediately (no semantic
  change, marginally more TCP packets).
- The guard still refuses any facility with live patient or
  operational data, and the `FOR UPDATE` + count + delete transaction
  is unchanged apart from ending before logging.

## Checklist

- [x] `go vet ./...` clean
- [x] `gofmt` clean on touched files
- [x] New D3 handler tests pass (audit-wired)
- [x] Existing lifecycle tests pass
- [x] Full suite `go test ./... -timeout 25m` — PASS (exit 0, all packages
  ok; handler 1166 s, notification 273 s, auth 86 s — slower than the
  usual ~11 min, CPU shared with a sibling agent's concurrent run;
  run on isolated DB `sigap_d3`, same server + migrations as `sigap_ci`)
- [ ] Scratch E2E on `/home/fikri/sigap-d3-scratch` — NOT RUN, needs go-ahead
- [ ] Live verify of FTB delete after deploy — NOT DONE, needs deploy + Fikri's tap
