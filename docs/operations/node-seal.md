# Node seal + signed checkpoints — Fase 2

Fase 2 of the decentralisation design: bind the audit chain head to a key
the database does not hold. Migration `0023_audit_checkpoints.sql`,
package `apps/api/internal/seal/`, CLI `apps/api/cmd/audit-checkpoint`,
verifier support in `apps/api/cmd/audit-verify`. Fase 1 (the chain
itself) is [audit-chain.md](audit-chain.md).

## Why

The v2 chain hash is unkeyed. Anyone with write access to the whole
database can recompute a self-consistent chain from genesis, and the
verifier would call it valid. A checkpoint is a signed statement —

> node `X`, at time `T`, the audit chain head was seq `N` with hash `H`

— made with an Ed25519 key that lives outside the database. Rewriting
history at or before a checkpointed head changes `H` and breaks the
statement. Only the head hash is published: a checkpoint contains no
audit content and no patient data.

**Claim boundary, exactly:** a checkpoint proves the chain was not
changed *after* the checkpoint. It does not prove the events in the
chain are true or complete. Completeness comes from the audit writer,
not from sealing. Do not claim more than this to a facility or auditor.

Ed25519 was chosen over ECDSA P-256: deterministic signatures, no
parameter choices, 32-byte keys, Go standard library support. The
symmetric `SIGAP_SIGNING_SECRET` (HMAC, engine checksums) is **not**
used here and must not be: a shared secret proves nothing to a third
party.

## Keys

- One key pair per node (today: per instance; the design's per-facility
  keys slot into the same shape via `node_id`).
- Private key: a mode-0600 file on the host, referenced by
  `SIGAP_NODE_KEY_FILE`. `SIGAP_NODE_PRIVATE_KEY` (PKCS#8 PEM or base64
  seed) exists for secret-manager injection; setting both is an error.
  The private key is never stored in the database, never logged, and
  never printed by any tool.
- `kid` is derived from the key: first 32 hex chars of
  `SHA-256(raw public key)`. A kid can never be reassigned to different
  material by configuration mistake.
- Public keys are published at `GET /.well-known/sigap-keys`
  (JWKS-shaped: `kty=OKP, crv=Ed25519, x=base64url(public key)`, plus
  `status` and `node_id`). The endpoint merges the operator file
  `SIGAP_NODE_PUBLIC_KEYS_FILE` with keys recovered from checkpoint
  rows, so old checkpoints stay verifiable after rotation even if the
  file only lists the current key. On conflict the more restrictive
  status wins (`revoked` > `retired` > `active`).

### Create the production key (operator action)

Key creation is an operator action on the host, by/with the owner. The
private key must never travel through chat, tickets, or this repo.

```sh
audit-checkpoint keygen -out /home/fikri/sigap-tools/node.key -node-id <node-id>
# prints ONLY the public key document; save it as the operator key file
chmod 600 /home/fikri/sigap-tools/node.key   # keygen already writes 0600
```

`keygen` refuses to overwrite an existing file: silently replacing a
node key would orphan every checkpoint the old key signed and look
exactly like a compromise.

Configuration (API + CLI):

| Variable | Meaning |
|---|---|
| `SIGAP_NODE_ID` | Node identity sealed into checkpoints, e.g. `sigap.chaerul.tech` |
| `SIGAP_NODE_KEY_FILE` | Private key file (CLI `create` only; the API never needs it) |
| `SIGAP_NODE_PUBLIC_KEYS_FILE` | Operator public-key document served by discovery |

The API only ever reads public material. Only the checkpoint CLI reads
the private key, and only in the `create` command.

### Rotation

1. `keygen` a new key file (new path; never overwrite).
2. Add the new public key to the operator key file as `active`, mark
   the old one `retired`. Keep both published.
3. Point `SIGAP_NODE_KEY_FILE` at the new key for the cron job.
4. Old checkpoints keep verifying: each names its `kid`, retired keys
   verify normally, and checkpoint rows carry a public-key snapshot.

### Compromise

Mark the key `revoked` in the operator key file and publish. Verifiers
reject checkpoints signed by a revoked key outright. Checkpoints after
the compromise time must not be trusted; re-anchor from the last clean
checkpoint with a fresh key and say so in the ops log. There is no way
to retroactively distinguish honest from forged signatures under a
leaked key — that is why the key file is 0600, off-database, and never
in chat.

## Checkpoint format (for third-party reimplementation)

The signature covers the canonical payload: a JSON object, keys in
exactly this order, no whitespace, nulls explicit, strings escaped only
for `"`, `\` and control characters (non-ASCII raw UTF-8), timestamps
UTC millisecond (`2026-12-14T16:00:00.000Z`):

```
{"v":1,"type":"sigap.audit_checkpoint","node_id":"...","kid":"...",
 "alg":"Ed25519","head_seq":N,"head_hash":"<hex>",
 "legacy_rows":N,"legacy_status":"none|unverified_pre_v2",
 "prev_checkpoint_hash":<hex|null>,"created_at":"<ts>"}
```

- `signature` = base64url(Ed25519.Sign(canonical payload)).
- `checkpoint_hash` = SHA-256(canonical payload), lowercase hex. The
  next checkpoint links to it as `prev_checkpoint_hash`, so the
  checkpoint sequence is itself a chain: deleting or reordering a
  published checkpoint breaks the link.
- `TestCheckpoint_Vector` in `apps/api/internal/seal/seal_test.go` pins
  the payload byte-for-byte.

Storage: `audit_checkpoints` (0023), append-only in the database
(trigger rejects UPDATE/DELETE/TRUNCATE for every role; privileges
revoked from PUBLIC), `checkpoint_seq` gapless under an advisory lock.
No audit action is written for checkpoint creation: it is an operator
CLI action, the signed append-only row is itself the record, and an
audit row would move the very head the checkpoint just sealed (breaking
cron idempotence).

Publication, no auth:

- `GET /.well-known/sigap-keys` — discovery key document.
- `GET /api/v1/public/audit-checkpoints?limit=N` — history, oldest
  first (default 30, max 365).
- `GET /api/v1/public/audit-checkpoints/latest` — newest, or
  `data: null` before the first.

### How the public paths are routed (tracked code)

The three paths are served by SvelteKit proxy routes in this repo —
`apps/web/src/routes/.well-known/sigap-keys/+server.ts`,
`apps/web/src/routes/api/v1/public/audit-checkpoints/+server.ts`, and
`.../audit-checkpoints/latest/+server.ts` — which forward to the Go
API over the internal Docker network (`SIGAP_API_INTERNAL`), the same
per-path pattern as the public facility catalog. The web tier is the
only Sigap service on the shared Traefik edge network; the API does
not join that network, so no other edge container can reach
`sigap-api:8080` directly, past the path restriction. Each proxy
exports GET only (writes get a SvelteKit 405), forwards no
credentials (neither the session JWT nor client-supplied
Authorization/Cookie headers — the answer must not depend on who
asks), forwards only `?limit=` on the history path, and preserves
the API's `Cache-Control: public, max-age=300`. Sibling paths
(`.../latest/extra`, `/.well-known/sigap-keys/extra`) have no route
file and stay 404; admin paths are not proxied here and keep their
403 without a token. `seal-proxy.test.ts` pins this surface. Two
SvelteKit semantics differ from the old Traefik rule and are
accepted: HEAD is answered from the GET handler with headers only
(200, no body — the same public document a GET returns), and a
trailing slash answers 308 to the canonical path instead of 404.
Writes answer 405 instead of falling through to the web 404.

History: these paths were first opened in production (15 Dec 2026)
by an untracked operator overlay (`docker-compose.prod-auth.yml` on
the host) that added a path-restricted Traefik router (`sigap-seal`,
priority 100, GET + the three exact paths) and put the API container
on the edge network. That overlay is superseded by the proxy routes
above and must be retired at the deploy that ships them, per the
transition below — otherwise the router keeps shadowing the proxies
and the API stays on the shared edge network for no reason. The
overlay file itself is **not** deleted: it also carries the auth
configuration the web tier needs. Only the `networks` + `labels`
block added to the `api` service for the seal router comes out.

#### Transition deploy (overlay router → proxy routes)

Order matters so the endpoints never close:

1. Backup first (next suffix in sequence), as for any deploy.
2. Deploy the new web build **with the overlay block still in
   place**. The `sigap-seal` router (priority 100) still wins for
   the three GET paths, so publication is uninterrupted while the
   proxy routes arrive shadowed.
3. Prove the proxies before trusting them, bypassing Traefik via
   the web container's loopback port:
   `curl http://127.0.0.1:3005/.well-known/sigap-keys`,
   `.../api/v1/public/audit-checkpoints/latest`, and
   `.../api/v1/public/audit-checkpoints?limit=5` must answer 200;
   a POST to any of them must answer 405, and
   `.../audit-checkpoints/latest/extra` 404.
4. Remove only the `labels` block from the `api` service in the
   overlay (keep `networks` for now), then
   `docker compose -f docker-compose.yml -f docker-compose.prod-ports.yml -f docker-compose.prod-edge.yml -f docker-compose.prod-auth.yml up -d api`.
   Traefik drops the `sigap-seal` router with the recreated
   container and the three paths fall through to the web router
   and its proxies. Expect a few seconds of 502 from the proxies
   while the API container recreates; do this at a quiet moment.
5. Verify from the internet (not loopback): the three GET paths
   answer 200 with `Cache-Control: public, max-age=300`, HTTP
   redirects to HTTPS, POST answers 405, `.../latest/extra` and
   `/.well-known/sigap-keys/extra` answer 404, an admin path
   without a token still answers 403, and an offline verification
   from the HTTPS responses exits 0 (below).
6. Remove the now-unused `networks: [default, edge]` block from
   the `api` service in the overlay and `up -d api` again (same
   brief recreate). Confirm the API container is no longer attached
   to the edge network (`docker inspect` network list) and repeat
   the internet checks from step 5. From here, no untracked file
   is involved in serving the publication endpoints: a deploy that
   forgets the overlay may break auth, but it cannot silently
   close the seal paths.

Rollback at any step: restore the saved copy of the overlay (the
`labels` + `networks` block on `api`) and `up -d api` with the same
compose file list; the `sigap-seal` router takes the three paths
back. Rolling back the web build alone also works while the overlay
block is still present. No data changes in either direction — the
checkpoints and keys are read-only publication.

## Create + schedule

```sh
DATABASE_URL=... SIGAP_NODE_ID=... SIGAP_NODE_KEY_FILE=/path/node.key \
  audit-checkpoint create
```

`create` verifies the whole audit chain first and refuses a broken one
— sealing an unverified head would sign a statement nobody checked. It
is idempotent on an unchanged head (returns the existing checkpoint),
so a daily cron is safe. Schedule it after the daily `audit-verify`
run (production: verify 03:47 WIB, checkpoint after it), and keep the
printed checkpoint JSON somewhere the database operator cannot rewrite
— that copy is the anchor. Publishing on the same host is the simple
first step (design §3b); RFC 3161 / PSrE timestamping is the later
upgrade when a facility or auditor needs Indonesian legal cover, and
the checkpoint format does not change for it.

## Verify (third party, offline)

```sh
# 1. Chain export + checkpoints + keys, from the node:
audit-verify -export > audit.jsonl            # needs DATABASE_URL
audit-checkpoint list > checkpoints.jsonl
curl https://<node>/.well-known/sigap-keys > keys.json

# 2. Anywhere, no database, no account:
audit-verify -file audit.jsonl -checkpoints checkpoints.jsonl -keys keys.json
# or signatures/linkage only:
audit-checkpoint verify -checkpoints checkpoints.jsonl -keys keys.json [-file audit.jsonl]
```

Exit codes: `0` verified, `1` broken (reason printed: forged/unknown/
revoked signer, tampered field, deleted/reordered checkpoint, head
hash mismatch = history rewritten after checkpoint, missing seq =
chain truncated), `2` usage/connection error.

## Deploy order for 0023

1. Backup first (next suffix in sequence).
2. Migrator one-off (schema 22 → 23) before/with the new API build. The
   new endpoints read `audit_checkpoints`; without the table they
   answer an honest 503, they do not break the rest of the API.
3. Operator creates the node key on the host (above), sets
   `SIGAP_NODE_ID` + `SIGAP_NODE_PUBLIC_KEYS_FILE` for the API, and
   installs the daily checkpoint cron after `audit-verify`.
4. Run the first `create`, then verify it offline from the published
   endpoints and record the result in the ops log.
