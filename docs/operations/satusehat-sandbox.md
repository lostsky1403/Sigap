# SATUSEHAT Sandbox — operator guide (Fase 4)

Status: **client library only, NOT_CONNECTED.** `apps/api/internal/satusehat`
implements the per-facility client (OAuth2 `client_credentials`, cached
token, Patient IHS lookup via MPI, Encounter create/update) with mock-server
tests. There is no HTTP route, no database write, no NIK collection, and no
configured credential anywhere. Production is untouched by this slice.

## Boundaries (do not cross without a new decision)

- **NIK is not collected or stored by SIGAP.** The lookup takes a NIK the
  caller already holds under a lawful basis and returns only the IHS number.
  Storing a resolved IHS belongs in `external_identifiers`
  (`system = 'ihs_number'`, sealed) behind a permission + audit action —
  that write path is a separate, decided slice.
- **Clinical resources are not implemented** (Condition, Observation,
  Procedure, MedicationRequest). SIGAP has no clinical module yet; nothing
  fabricates diagnosis/procedure/prescription content to fill a payload.
- **Credentials belong to one facility Organization.** One
  Client ID/Secret pair serves exactly one Organization ID; the client
  refuses a different Organization locally before any call.
- **Mode is explicit.** `sandbox` and `production` are separate values with
  separate documented hosts, and each mode refuses the other mode's host.
  There is no default mode: unset means off, fail-closed.

## Registering for the sandbox (operator steps)

Verified against the official SATUSEHAT Platform documentation on
2026-12-15:

1. Open <https://satusehat.kemkes.go.id/platform> → **Masuk** → **Daftar**,
   complete the registration form and the user survey, then activate the
   account from the confirmation email.
   (Docs: `/platform/docs/id/registration-guide/registration/`)
2. Log in, select the **Sandbox** environment, open **Kode Akses API**, and
   read the **Organization ID**, **Client ID**, and **Client Secret**.
   The sandbox is open without verification; production credentials require
   the verified ("Terdaftar") registration and stay bound to the facility.
   (Docs: `/platform/docs/id/api-code/access-sandbox/`)
3. Hand the three values to the operator channel through the **Secure
   Vault** — never chat, never the repository, never a ticket. The secret
   is then placed in a mode-0600 file on the host (below) and nowhere else.

## Configuration

Either environment variables:

```sh
SIGAP_SATUSEHAT_MODE=sandbox
SIGAP_SATUSEHAT_ORGANIZATION_ID=<organization id>
SIGAP_SATUSEHAT_CLIENT_ID=<client id>
SIGAP_SATUSEHAT_CLIENT_SECRET=<client secret>
```

or, preferred, a credentials file (mode 0600, outside the repo; a
group/world-readable file is refused at load):

```sh
SIGAP_SATUSEHAT_MODE=sandbox
SIGAP_SATUSEHAT_CREDENTIALS_FILE=/home/fikri/sigap-tools/satusehat-sandbox.json
```

```json
{"organization_id":"...","client_id":"...","client_secret":"..."}
```

`SIGAP_SATUSEHAT_AUTH_BASE_URL` / `SIGAP_SATUSEHAT_FHIR_BASE_URL` exist for
tests and a documented endpoint move; https is required (http only on
loopback) and cross-mode hosts are refused.

Documented endpoints:

| Mode | Auth | FHIR R4 base |
| --- | --- | --- |
| sandbox | `https://api-satusehat-stg.dto.kemkes.go.id/oauth2/v1` | `https://api-satusehat-stg.dto.kemkes.go.id/fhir-r4/v1` |
| production | `https://api-satusehat.kemkes.go.id/oauth2/v1` | `https://api-satusehat.kemkes.go.id/fhir-r4/v1` |

Token: `POST {auth}/accesstoken?grant_type=client_credentials` with
`client_id`/`client_secret` form fields; `expires_in` is 3599s. After a
failed token request SATUSEHAT rate-limits auth to 1 request/minute — the
client backs off for a minute instead of hammering.

## Activation sequence (once sandbox credentials exist)

1. Place the credentials file (0600) and set `SIGAP_SATUSEHAT_MODE=sandbox`
   in a non-production runner first. Nothing in the live stack reads these
   variables yet; wiring a caller is the next decided slice.
2. Smoke in order, dummy data only: token → Patient IHS lookup for a
   published sandbox dummy NIK → Encounter create (planned) → Encounter
   update (finished) against the sandbox Organization.
3. Record evidence (statuses, Encounter id/version) without logging the
   NIK, the token, or the secret. Errors from the client carry status +
   resource only, by construction.
4. Production activation is a separate decision: verified registration,
   facility-owned credentials, per-facility configuration, and the
   external-identifiers write path with its permission + audit action.

## Client behaviour contract

- Fail-closed: incomplete config, unknown mode, or a readable-by-others
  credentials file stops before any network I/O.
- Token cached until 60s before expiry; one 401 → one refresh + replay.
- Retries: transport errors and 5xx only, bounded (3 attempts, backoff);
  4xx business-rule responses are never retried blindly.
- Patient lookup: zero MPI matches = not found; more than one = ambiguous,
  human resolution — identity is never guessed.
- Encounter: status mapped from the SIGAP lifecycle
  (`booked→planned`, `checked_in→in-progress`, `completed→finished`,
  `cancelled/no_show→cancelled`); unknown words are an error. Corrections
  PUT the same Encounter id.
