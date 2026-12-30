# SATUSEHAT Sandbox — operator guide (Fase 4)

Status: **wired behind a flag that ships OFF; sandbox smoke proven
2026-12-30.** `apps/api/internal/satusehat` is the per-facility client
(OAuth2 `client_credentials`, cached token, Patient IHS lookup via MPI,
Encounter create/update, Condition create) and
`apps/api/internal/satusehatsync` is its caller: the
`external_identifiers` write path, the Encounter sync outbox
(migration 0028) and its worker. Everything is gated on
`SIGAP_SATUSEHAT_ENABLED` (default off). Flag off means zero behaviour
change: the configuration file is not read, no sync row is enqueued,
no worker runs, and the three admin routes answer an honest 503.
Production runs with the flag off until an operator turns it on for a
configured facility — that, plus an accepted egress (see below), is
what "connected" will mean.

## Boundaries (do not cross without a new decision)

- **NIK/IHS are recorded only through the gated admin endpoint**,
  sealed in `external_identifiers` (envelope + blind index, migration
  0027), behind `patient.identifier.manage` (super_admin +
  facility_admin) with an audit row that names the system and outcome,
  never the value. The value is never logged, never echoed in a
  response, and never decrypted on a read path. Recording is an
  operator act under the facility's lawful basis; SIGAP does not
  collect NIK from citizens.
- **No clinical content is fabricated.** SIGAP has no clinical module
  and records no diagnosis, so a synced Encounter is created `arrived`
  and the sync row reads `awaiting_diagnosis`: the sandbox proved
  `finished` requires a stored Condition, and inventing one (the smoke
  used a dummy ICD-10) is never acceptable for a real visit. The
  Condition create + finished update sequence exists in code and is
  mock-tested, driven by a diagnosis source that production wiring
  leaves empty until a clinical module records real diagnoses.
  Observation, Procedure and MedicationRequest are not implemented.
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

## Configuration (wired path)

The master flag and the per-facility file:

```sh
SIGAP_SATUSEHAT_ENABLED=true
SIGAP_SATUSEHAT_CONFIG_FILE=/home/fikri/sigap-tools/satusehat-facilities.json
# optional: worker poll interval (default 60, clamped 5..3600)
SIGAP_SATUSEHAT_SYNC_INTERVAL_SECONDS=60
```

The file maps SIGAP `facility_id` to that facility's SATUSEHAT binding.
It holds client secrets: mode **0600**, outside the repo and the
database; a group/world-readable file is refused, and flag-on with a
missing/invalid file refuses the boot rather than syncing nothing
silently. Dummy example (never commit a real one):

```json
{
  "11111111-1111-4111-8111-111111111111": {
    "environment": "sandbox",
    "organization_id": "00000000-0000-4000-8000-000000000000",
    "client_id": "dummy-client-id",
    "client_secret": "dummy-client-secret",
    "location_id": "00000000-0000-4000-8000-000000000001"
  }
}
```

- `environment` is `sandbox` or `production`, explicit per facility,
  no default; each mode refuses the other mode's host.
- `organization_id` is the **parent Organization** (smoke lesson:
  `serviceProvider` and the Encounter identifier system carry the
  parent; a sub-organization id is rejected).
- `location_id` is optional; when set it travels on the Encounter.
- A facility with no entry is not connected: its completed visits
  record a visible `skipped / facility_not_configured` sync row.

The older single-facility variables (`SIGAP_SATUSEHAT_MODE`,
`SIGAP_SATUSEHAT_ORGANIZATION_ID`, `SIGAP_SATUSEHAT_CLIENT_ID`,
`SIGAP_SATUSEHAT_CLIENT_SECRET`, `SIGAP_SATUSEHAT_CREDENTIALS_FILE`)
still configure the client library directly (smoke scripts, tests);
the wired worker reads only the flag + per-facility file.
`SIGAP_SATUSEHAT_AUTH_BASE_URL` / `SIGAP_SATUSEHAT_FHIR_BASE_URL` remain
the documented endpoint-move / test overrides (https required, http
only on loopback, cross-mode hosts refused).

Documented endpoints:

| Mode | Auth | FHIR R4 base |
| --- | --- | --- |
| sandbox | `https://api-satusehat-stg.dto.kemkes.go.id/oauth2/v1` | `https://api-satusehat-stg.dto.kemkes.go.id/fhir-r4/v1` |
| production | `https://api-satusehat.kemkes.go.id/oauth2/v1` | `https://api-satusehat.kemkes.go.id/fhir-r4/v1` |

Token: `POST {auth}/accesstoken?grant_type=client_credentials` with
`client_id`/`client_secret` form fields; `expires_in` is 3599s. After a
failed token request SATUSEHAT rate-limits auth to 1 request/minute — the
client backs off for a minute instead of hammering.

## How a visit syncs (flag on)

1. An operator records the patient's NIK (or Nomor IHS) via
   `PUT /api/v1/admin/patients/{id}/external-identifiers`
   (`patient.identifier.manage` at the named facility). NIK must be
   exactly 16 digits; the same value for another patient is a 409 that
   reveals nothing about the holder; replacing a value returns it to
   `unverified`. `GET` on the same path lists statuses only.
2. When a visit completes — queue ticket `in_service -> completed`
   (walk-ins and checked-in appointments both mint a ticket), or
   appointment `queued -> completed` (converges on the ticket's row) —
   one `satusehat_encounter_sync` row is enqueued. Missing
   preconditions land as `skipped` with a reason
   (`facility_not_configured`, `patient_identifier_missing`,
   `patient_not_linked`), visible in the status list, never silence.
   A failed enqueue never fails the visit.
3. The worker (goroutine in the api, interval above) claims due rows:
   stored IHS, else MPI lookup by stored NIK and the resolved IHS is
   persisted sealed + `verified` + `source=satusehat`; Encounter
   created `arrived`; with a recorded diagnosis, Condition created then
   Encounter updated `finished` (`diagnosis.use` DD); without one the
   row stops at `awaiting_diagnosis`. Retries are bounded exponential
   backoff (1m/5m/15m/1h, 5 attempts) then dead-letter `failed` with a
   sanitized error code (`http_500`, `patient_not_found`,
   `ambiguous_patient`, ...). Response bodies are never stored: they
   can echo a NIK.
4. `GET /api/v1/admin/satusehat/sync` (`satusehat.sync.read`,
   facility-intersected) lists per-visit status: `pending`, `sent`,
   `awaiting_diagnosis`, `failed`, `skipped`, with reason, attempts
   and timing — never a NIK/IHS value.

## Activation sequence

1. Place the per-facility file (0600) with `environment: "sandbox"`
   for one facility, set the flag in a non-production runner first,
   record a dummy patient's dummy NIK, complete a dummy visit, and
   watch the sync row move. (From the production VPS this will 403 —
   see egress below; use an accepted network.)
2. Production activation is a separate decision per facility:
   verified ("Terdaftar") registration, facility-owned credentials, a
   real fasyankes, and `environment: "production"` in that facility's
   entry. Nothing in this slice turns production on.

## Client behaviour contract

- Fail-closed: incomplete config, unknown mode, or a readable-by-others
  credentials file stops before any network I/O.
- Token cached until 60s before expiry; one 401 → one refresh + replay.
- Retries: transport errors and 5xx only, bounded (3 attempts, backoff);
  4xx business-rule responses are never retried blindly.
- Patient lookup: zero MPI matches = not found; more than one = ambiguous,
  human resolution — identity is never guessed.
- Encounter: status mapped from the SIGAP lifecycle
  (`booked→planned`, `checked_in/queued→arrived`,
  `in_service→in-progress`, `completed→finished`,
  `cancelled/no_show→cancelled`); unknown words are an error.
  `finished` without a stored Condition is refused locally. Future
  period datetimes are refused locally. Corrections PUT the same
  Encounter id; the identifier system is
  `http://sys-ids.kemkes.go.id/encounter/<parent Organization id>`.

## Sandbox smoke evidence (2026-12-16 → 2026-12-30)

The sandbox was smoked from the operator's laptop on an Indonesian
network with published dummy data only. No secret, token, or dummy NIK is
recorded here.

History:

- **2026-12-16:** token HTTP 200, but every FHIR call (Organization
  detail/search/create, Location search/create, Patient search/detail)
  failed HTTP 500 with the identical gateway fault
  `ServiceCallout SC-PostProcessor ... ResponseCode 404 is treated as
  error`. The access type was verified as **Fasyankes**, the correct
  profile (Patient GET/PATCH, Encounter GET/PATCH/POST/PUT); the fault
  was sandbox Organization provisioning on the SATUSEHAT side, not the
  request shape or credentials.
- **2026-12-17:** Patient lookup then answered HTTP 404
  OperationOutcome "Unable to process response." Escalated to the
  Kemenkes helpdesk with transcripts and screenshots.
- **2026-12-20:** helpdesk forwarded the report to the related team as
  ticket **#TICKET-0003115433**.
- **2026-12-24:** helpdesk asked to retry following the sandbox
  access-code guide. The guide only covers reading the sandbox codes and
  choosing the access type, both already done; provisioning was not
  stated fixed.
- **2026-12-30:** retest passed end to end — **SMOKE OK**:

  | Step | Result |
  | --- | --- |
  | Token | HTTP 200 |
  | Organization detail / sub-org search | HTTP 200 (existing sub-org reused) |
  | Location search | HTTP 200 (existing Location reused) |
  | Patient dummy MPI search | HTTP 200, IHS ending `…5538` |
  | Encounter create (`arrived`) | HTTP 201 |
  | Condition create (ICD-10 `Z02.9`) | HTTP 201 |
  | Encounter update (`finished`) | HTTP 200 |

Lessons that cost iterations, keep them:

- **`serviceProvider` is the parent Organization**, not the registered
  sub-organization; the sub-org id is rejected
  (`wrong organization ID provided by serviceProvider`). The Encounter
  identifier system likewise uses the parent Organization ID.
- **Datetimes must be real ISO 8601 with colons and not in the
  future.** On Windows, .NET custom-format `:` is replaced by the locale
  time separator (`.` on the operator laptop produced
  `2026-12-30T06.59.22Z`, rejected); format with `InvariantCulture`.
  Start/end a few minutes in the past so clock skew cannot make the
  period a future date.
- **Updating an Encounter to `finished` requires `diagnosis`**, and
  `diagnosis.condition` must reference a Condition already stored on
  the server — create the Condition first (dummy ICD-10 `Z02.9`,
  category `encounter-diagnosis`), then PUT the Encounter with
  `diagnosis.use` = `DD` (Discharge diagnosis), rank 1.
- **The diagnosis-role coding system is
  `http://terminology.hl7.org/CodeSystem/diagnosis-role`.** The official
  Kemenkes Encounter page example writes
  `https://www.hl7.org/fhir/Codesystem-diagnosis-role`, which their own
  sandbox server rejects as an invalid coding system; do not "fix" the
  value back to the documentation example.
- **Egress matters:** from the production VPS the sandbox token endpoint
  answers HTTP 403 HTML before authentication (WAF/geo block on that
  egress), while the same credentials succeed from an Indonesian
  network. A wired client on that VPS will hit the same 403 until an
  accepted egress exists; smoke from an Indonesian network meanwhile.

Still open after the wiring: **accepted egress for the server** (the
VPS 403 above is unresolved — a wired worker there will retry and
dead-letter honestly until an accepted egress exists), a clinical
module that records real diagnoses (until then synced Encounters stay
`arrived` / `awaiting_diagnosis`), and production activation per
facility with a real fasyankes — each a separate decided slice.
