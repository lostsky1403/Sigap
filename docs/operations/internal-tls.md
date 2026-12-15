# Internal transport TLS — Fase 3 slice 6

Design §3f requires verified TLS on internal paths, not only at the public
edge. This slice closes the internal plaintext/unverified paths that carry
patient data. Companion: [dpia.md](dpia.md) (the Pasal 34 UU PDP assessment
this slice completes), [field-encryption.md](field-encryption.md) (slices
1–5, data at rest).

## Path map (before this slice, at `bbd8895`)

| Path | Carries | Before | Evidence |
|---|---|---|---|
| browser → web | patient + session | HTTPS, Traefik edge termination | `docker-compose.yml` traefik labels; `SIGAP_TLS_TERMINATED` guard |
| web → api | patient data, session/JWT headers, SSE bed events | **plain HTTP** `http://api:8080` | `docker-compose.yml:192`, `apps/web/src/lib/server/proxy.ts:87`, `apps/web/src/routes/api/v1/events/beds/+server.ts:13`, api `ListenAndServe` `apps/api/cmd/server/main.go:635` |
| api → engine gRPC | **plaintext patient name/phone**, gender, DOB, sealed envelopes | **insecure by default**; `SIGAP_GRPC_TLS=true` loaded a hardcoded CA for a server with no TLS, so enabling it only broke the dial | `apps/api/internal/grpc/client.go:37-48`, engine `Server::builder()` no TLS `apps/queue-engine/src/main.rs:69` |
| api → postgres | everything the API reads/writes | `sslmode=require` to a self-signed cert — encrypted, **peer never verified** | `docker-compose.yml:16,128`, `dbpool.New` `main.go:354` |
| engine → postgres | patient rows, medical_records | same `sslmode=require`, unverified | `docker-compose.yml:90`, `PgPool::connect` `main.rs:59` |
| web → postgres | Better Auth identity/session schema | URL unset in compose; if set, loopback targets got `rejectUnauthorized:false`, others passed through unverified-by-policy | `apps/web/src/lib/server/db.ts:24,38,54` |
| api → SMTP / notification | masked contact, template body | provider URL scheme decides (smtps/STARTTLS), unchanged by this slice | `.env.example` notification section |

## What this slice installs

One internal CA, operator-generated on the host
(`scripts/ops/gen-internal-certs.sh`), one leaf per service
(api / engine / postgres; web holds only the CA). Production wiring is
`docker-compose.prod-tls.yml`; each container bind-mounts **only its own**
certificate directory read-only at `/run/sigap-certs`, so a compromised
container cannot read another service's key.

| Path | After |
|---|---|
| web → api | `https://api:8080`; api terminates TLS with its leaf; web verifies against the internal CA via `NODE_EXTRA_CA_CERTS`. `resolveApiBase` refuses `http://` outside local (503 + precise log). |
| api → engine | gRPC **mTLS**: api presents its leaf, engine requires a client cert chaining to the internal CA and presents its own leaf (SAN `rust-engine`); api verifies peer + hostname. Wrong CA or missing client cert = connection never readies. |
| api/engine/web → postgres | `sslmode=verify-full&sslrootcert=/run/sigap-certs/ca.crt`; postgres presents its internal-CA leaf (SAN `postgres`) instead of the dev self-signed cert. |
| local dev | unchanged plaintext/`sslmode=require` self-signed, so `docker compose up` still works out of the box. |

Env contract (same three files every Go/Rust service reads):
`SIGAP_INTERNAL_TLS_CA_FILE`, `SIGAP_INTERNAL_TLS_CERT_FILE`,
`SIGAP_INTERNAL_TLS_KEY_FILE`, plus `SIGAP_GRPC_TLS=true` on the api and
`SIGAP_CERTS_DIR` (host path) for compose/preflight.

### Fail-closed rules

- Explicit non-local `SIGAP_ENV` (staging/production): api refuses to boot
  without all three files loadable, `SIGAP_GRPC_TLS=true`, and a
  `verify-full` database URL (`config.GuardInternalTLS`); engine refuses
  to boot without its three files; web refuses a plaintext upstream and a
  non-`verify-full` database URL. Missing, unreadable, mismatched, or
  wrong-CA certificates therefore stop the deploy — there is no plaintext
  fallback anywhere in this slice.
- Partial configuration (some but not all files) refuses in **every**
  environment, local included: half-configured TLS is a typo, not a mode.
- `scripts/ops/preflight-production-env.sh` requires `SIGAP_CERTS_DIR`
  with the full file set before any build/up; the overlay's `:?` guards
  fail compose interpolation without it.
- Unset `SIGAP_ENV` keeps the pre-existing `GuardTLS` semantics (local
  tools); the production overlays + preflight already refuse unset.

### Honest residue (not claimed)

- **web → api is server-auth TLS, not mTLS.** The api accepts any TLS
  client that reaches it on the Docker network; request authentication
  (JWT/session + RBAC) is unchanged and remains the gate. Client
  certificates for the web tier need an undici dispatcher dependency in
  the SvelteKit server; deferred to a later slice, compensated meanwhile
  by loopback-only host ports (`docker-compose.prod-ports.yml`) and the
  api not joining the shared edge network.
- **api healthcheck** probes `https://localhost:8080/health` with
  `--no-check-certificate` inside the container (alpine wget cannot pin
  the internal CA). It proves liveness only; identity is verified by the
  web tier on every real request.
- **Notification SMTP** transport security stays provider-configured
  (smtps/STARTTLS); this slice does not change it. Masking + consent
  gates are the existing controls (DPIA §5).
- **Host-level access** (root on the VPS, Docker socket) still sees
  everything; TLS protects the network paths, not the host. Field
  encryption + age backups bound what a stolen dump reveals.

## Operator procedure (production)

Private keys are generated on the VPS by/with the owner and never pass
through chat, tickets, or this repo.

1. Backup first, with a distinct suffix so this deploy's restore point is
   identifiable (see BACKUP_RESTORE.md): run the normal backup and copy
   the resulting `.dump.age` + `.sha256` to `*-pre-internal-tls.*` names,
   or set the backup label/suffix your runbook uses. Verify the checksum.
2. Generate certificates into a **new** directory:
   `sh scripts/ops/gen-internal-certs.sh /path/to/certs-<date>`
   If postgres cannot read its key (container uid 70):
   `sudo chown 70:70 /path/to/certs-<date>/postgres/key.pem` (mode stays 600).
   Move `ca.key` offline (password manager / age-identity location); the
   host only needs it again at leaf rotation.
3. Set `SIGAP_CERTS_DIR=/path/to/certs-<date>` in the deploy environment
   and run `sh scripts/ops/preflight-production-env.sh` — it must PASS.
4. Deploy with the overlay added **last**:
   `docker compose -f docker-compose.yml -f docker-compose.prod-ports.yml -f docker-compose.prod-edge.yml -f docker-compose.prod-tls.yml up -d --build`
   Order inside compose is dependency-driven; postgres restarts with the
   new leaf first, then engine (mTLS), api (HTTPS + mTLS client), web.
   Expect a brief window where old api/web containers cannot talk to the
   restarted postgres/engine — deploy in a quiet window.
5. Verify: all containers healthy; `https://<public-host>` loads; a queue
   generate + admin login work end-to-end; api logs show
   `api listening with internal TLS`; engine logs show `(mTLS: true)`;
   no `insecure transport` / `PLAINTEXT` warnings anywhere.

### Rollback

Certificates are additive; rollback is removing the overlay, not deleting
certificates:

1. Redeploy the previous image set **without**
   `-f docker-compose.prod-tls.yml` (previous compose invocation exactly).
   Postgres returns to the dev self-signed cert in the `pgcerts` volume
   (untouched by this slice), clients return to `sslmode=require`, web →
   api returns to HTTP, gRPC to plaintext. No data migration is involved;
   schema is unchanged.
2. If the new code is already running without the overlay it will refuse
   to boot non-local (by design) — roll code and overlay back together.
3. Keep the certificate directory for the retry; delete it only after a
   successful deploy supersedes it or the CA is retired.

### Rotation

- **Leaf rotation (yearly, or on suspected key exposure):** generate a
  fresh directory with the script (new CA included is fine), swap
  `SIGAP_CERTS_DIR`, redeploy with the overlay. All services restart
  together, so no mixed-CA window exists. Old directory deleted after
  verification.
- **CA rotation without downtime** (only if a rolling restart ever
  matters): concatenate old+new CA into every `ca.crt` bundle first,
  redeploy, then swap leaves service by service, then drop the old CA
  from the bundle. The Go/Rust/Node/Postgres verifiers all accept PEM
  bundles.
- **Expiry:** leaves 365 days, CA 5 years. Calendar a rotation reminder
  at leaf day ~330; an expired leaf fails closed (deploy stops) rather
  than downgrading — that is intentional, and the reminder is what keeps
  it from becoming an outage.
