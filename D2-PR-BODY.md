# fix(api,web): bound the pool, time out the proxy chain, and log every request (DEFECT 2)

## What

`/admin/audit` never loaded (spinner "Memuat data" >90 s, 3 visits) and the
admin lists took 30–40 s. The 8 Dec 2026 diagnosis proved it was not a
deadlock and not a crash: the API ran on pgxpool's silent default pool,
and no layer in the web chain had a timeout, so a queue looked exactly
like a hang. This PR fixes all three halves of that:

1. **Pool — explicit, sized, one place.** New `apps/api/internal/dbpool`
   builds every shipped pool via `pgxpool.ParseConfig` with an explicit
   `MaxConns`: API server **16**, notification-worker 4, bootstrap 2.
   `ci-migrate` is intentionally untouched (serial one-shot; the default
   is fine there). `SIGAP_DB_MAX_CONNS` overrides the server size at
   deploy time; out-of-range values clamp to [1, 100] with a warning,
   never a refusal to boot. `MaxConnLifetime` 30m recycles connections
   so a half-dead TCP connection cannot linger for the process lifetime;
   `HealthCheckPeriod` stays at the pgxpool default (1m) — idle
   connections are already pinged before reuse.
2. **Timeouts — the whole web chain.** New shared proxy
   `apps/web/src/lib/server/proxy.ts` (`proxyUpstream`, 15 s): all 43
   non-streaming `/api/v1/*` routes now go through it (their per-file
   header/body assembly is unchanged). A hung upstream answers **504**
   with the `{success, error}` envelope instead of hanging; any other
   transport failure answers **502**. `apiFetch` gains a 20 s budget
   (overridable per call via `timeoutMs`) and a new `timeout` error
   kind: 504 maps to it, a client-side budget expiry maps to it, a
   caller abort is still `aborted`, and the timeout message is
   "Permintaan ke server habis waktu. Coba lagi." with retry offered.
   The SSE live-beds proxy is deliberately untouched — a stream is
   long-lived by design.
3. **Visibility — request logging.** New `identity.RequestLogger`
   middleware (inside `RequestIDMiddleware`, outside everything else)
   logs one line per request: method, path, status, duration_ms,
   request_id. No headers, query string, or body — nothing that can
   carry a token, a code, or a phone number. `/health` and `/readyz`
   are skipped (orchestrator probes would drown the log); their
   failures still surface via the existing readyz warnings. The
   recorder forwards `Flush`, so the SSE stream is unaffected.
4. **Postgres logging (compose).** `docker-compose.yml` now starts
   Postgres with `log_lock_waits=on` and
   `log_min_duration_statement=1000`, so the next lock-wait incident
   is diagnosable from the Postgres log alone. See "Manual steps"
   below — this only takes effect where this compose file actually
   starts Postgres.

Deliberately **not** in this PR:

- **No new migration.** The audit list query was measured, not
  assumed: with 60k seeded rows the list answers in <1 ms via the
  existing `idx_audit_events_occurred_at` (unfiltered, facility- and
  action-filtered), the facility-filtered COUNT in ~5 ms via the
  facility bitmap. `COUNT(*)` unfiltered still seq-scans (12 ms at
  60k rows) — inherent to counting the whole append-only table, not
  the defect. A new index would add write overhead for no measurable
  gain. `TestAuditList_UsesOccurredAtIndex` pins the index usage so
  a future regression is caught by EXPLAIN, not by a user.
- **No change to the DELETE guard** (the self-defeating
  `audit_events` count) — that is D-3's scope, in a sibling branch.
- **2FA untouched, FTB untouched.**

## Why 16

VPS: 2 vCPU, Postgres `max_connections=100`. One admin request
checks out several connections in sequence (auth/RBAC → scope →
query → audit write: previous-hash SELECT + INSERT), and a dashboard
polls 4–5 lists in parallel. 3 concurrent dashboard loads × 5 lists
= 15 simultaneous checkouts; 16 serves that burst instead of
queueing it. Larger would not help: beyond ~2× vCPU active queries
just contend on CPU. Steady-state budget stays ample: API 16 +
worker 4 + transient bootstrap/ci-migrate + a few admin psql
sessions ≈ 25 of 100. The old value was 4 (`max(4, NumCPU)` on
2 vCPU) — fewer connections than one dashboard's parallel polls.

## How to verify

- `go test ./...` (handler suite ~11 min), `go vet`, `gofmt`
  (see notes on pre-existing drift below).
- `pnpm --filter sigap-web test:unit` (1011 tests) and
  `pnpm --filter sigap-web check` (0 errors, 0 warnings).
- New tests: `dbpool` (config carries 16, env override, clamp,
  invalid override falls back); `identity` request logging
  (method/path/status/duration/request_id, no query string leak,
  403s logged, probes skipped, Flush passes through);
  `TestAuditList_UsesOccurredAtIndex` (EXPLAIN proves the index);
  `proxy.test.ts` + `client.test.ts` timeout suites, each with a
  **negative control** (the same never-resolving fetch, without a
  timeout, provably never settles — the 504/`timeout` comes from
  the timer, not from the mock giving up).
- Scratch E2E (not run — needs Fikri's go-ahead):
  `/home/fikri/sigap-d2-scratch`. Suggested: deploy this branch to
  the scratch stack, log in as admin, open `/admin/audit` with the
  facility filter, and confirm the table renders in seconds; then
  stop the API container and confirm the page shows the timeout
  error with retry within ~20 s instead of spinning.

## Manual steps (deploy-time, not code)

- **Confirm the VPS Postgres gets the new settings.** This PR adds
  them to `docker-compose.yml`'s postgres `command:`. If production
  starts Postgres from a different invocation, apply the same two
  settings there instead:
  `ALTER SYSTEM SET log_lock_waits = 'on'; ALTER SYSTEM SET
  log_min_duration_statement = '1000'; SELECT pg_reload_conf();`
  then verify with `SHOW log_lock_waits; SHOW
  log_min_duration_statement;`.
- **Optional pool tuning without a redeploy of code:**
  `SIGAP_DB_MAX_CONNS=<n>` on the api service (1–100, clamped).
  The default 16 needs no env var.

## Risk

- **Proxy refactor (43 files):** mechanical, header/body assembly
  preserved per file, covered by the updated `proxy-config.test.ts`
  (which now forbids any direct `fetch(` outside SSE) plus
  `proxy.test.ts`. The one behavioural change is intentional:
  a hung upstream now 504s at 15 s instead of hanging, and a dead
  upstream now 502s instead of SvelteKit's unhandled 500.
- **Pool 16 vs 4:** more concurrent Postgres backends. Bounded
  by the calculation above; watch `pg_stat_activity` after deploy.
  If the VPS ever grows past 2 vCPU, revisit — the number is
  documented in `dbpool`'s package comment, not magic.
- **Request logging:** one slog line per request. Volume is
  proportional to traffic; probes are excluded. No PII is logged
  by construction (no headers/query/body).
- **No migration, no schema change.** Rollback is a plain redeploy
  of the previous image.

## Checklist

- [x] `go test ./...` green — 15 packages, 0 failures (handler suite
  1063 s, notification 196 s; run against an isolated throwaway
  database `sigap_d2` on the same pgdata-p09 server, because the
  first run against the shared `sigap_ci` collided with a concurrent
  suite run from a sibling agent — two runners sharing one
  `test_scope` schema; the 29 failures were all `test_scope`
  collisions, none in code I touched, and the isolated re-run
  passes clean)
- [x] `go vet` clean
- [x] `gofmt` clean on changed lines — see note: `gofmt -l`
  flags 3 files (`cmd/notification-worker/main.go`,
  `cmd/server/cors_test.go`, `cmd/server/facilities_routing_test.go`)
  for Go 1.26 doc-comment reformatting (`*` → `-` in lists) that
  predates this change (verified at base via `git stash`); the
  diffs there are not mine and I left them alone rather than
  adding unrelated reformatting noise.
- [x] `pnpm --filter sigap-web test:unit` green (63 files, 1011 tests)
- [x] `pnpm --filter sigap-web check` 0 errors, 0 warnings
- [x] `vite build` green; `tests/build-verification.test.js` and
  `tests/auth-actions.test.js` pass
- [ ] `tests/proxy-contracts.test.js` fails — **pre-existing**,
  identical failure at base `08a639d5` (manifest lists 41 files,
  disk has 42: `admin/appointments/options/+server.ts` is not in
  the manifest). Not caused by this PR; left alone.
- [ ] Scratch E2E — awaiting go-ahead (see "How to verify")
- [ ] 2FA admin still off (flag false) — untouched by this PR,
  restore is a separate step owned elsewhere
- [ ] FTB (`b0463f3b-8c31-4247-90f3-672e9bafddb2`) still in prod —
  untouched
