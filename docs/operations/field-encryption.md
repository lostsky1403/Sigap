# Field-level encryption + blind index + patient identity + external identifiers + consent hash — Fase 3 slices 1–5

Fase 3 of the decentralisation design (§3f): patient-identifying columns
stop being plaintext, and the three patient representations become one.
Migrations `0024_field_encryption.sql` (slice 1),
`0025_medical_records_encryption.sql` (slice 2),
`0026_patient_identity.sql` (slice 3) and
`0027_external_identifiers_consent.sql` (slices 4+5), package
`apps/api/internal/fieldcrypto/`, operator CLI `apps/api/cmd/field-encrypt`.
Fase 1 (audit chain) is [audit-chain.md](audit-chain.md); Fase 2 (node
seal) is [node-seal.md](node-seal.md). This slice is the foundation the
rest of Fase 3 builds on; the slice plan is at the end.

## Why

Before this slice, name/phone/gender/date-of-birth on `patients`,
name/phone/check-in-code/notes on `appointments`, and the consent
subject phone on `patient_consents` were plaintext columns. Any database
dump, backup file, or read replica was a full patient list, and the
audit chain (Fase 1/2) proved the history was unmodified while the data
itself sat readable. Now those values are AES-256-GCM envelopes under a
key the database does not hold, and equality lookup/uniqueness run on
keyed HMAC blind indexes — not plain SHA-256, whose small Indonesian
phone-number space is a dictionary attack waiting to happen.

**Claim boundary, exactly:** a dump or backup without the key file no
longer reveals these fields. The running API still decrypts for
authorised operators and for the citizen flows that need the values;
this is protection at rest, not end-to-end encryption, and it does not
cover `app_users` identity beyond the proven link below, or transport
encryption (slice 6). Slice 2 closed the two slice-1 exclusions —
`medical_records.patient_phone` is sealed and notification contact
hashes are keyed — with one honest residue: legacy notification rows
whose source contact no longer exists keep a plain-SHA-256 hash until
deleted (below). Backups are additionally age-encrypted client-side
(slice 2, [BACKUP_RESTORE.md](BACKUP_RESTORE.md) §5), so a stolen
backup needs both the age identity and the field key. NIK is still not
collected anywhere.

## What is encrypted, what is not

| Table | Sealed (+ blind index where marked) | Stays plaintext, and why |
|---|---|---|
| `patients` | `full_name`, `phone` (blind), `gender`, `date_of_birth` | `id`, `created_at` — routing/audit shape, no identity |
| `appointments` | `patient_display_name`, `patient_phone` (blind), `checkin_code` (blind, folded), `notes` | `facility_id`, `service_unit_id`, schedule/practitioner/account ids, `appointment_time`, `status`, check-in/completion timestamps, `queue_ticket_id` — operational lifecycle every queue/availability query needs; they carry no patient identity on their own |
| `patient_consents` | `patient_phone` (blind) | `appointment_id`, `purpose`, `text_version`, `text_hash`, `grantee_type`/`grantee_id`, `expires_at`, `granted_at`, `withdrawn_at`, `withdrawn_via` — the ledger's evidentiary shape (slice 5) |
| `external_identifiers` | `value` (blind, domain `external_identifier` over `system\|normalised`) | `patient_id`, `system`, `verification_status`, `verified_at`, `source`, timestamps — mapping shape, no identity on its own. **Empty until SATUSEHAT onboarding; no write path exists yet** |
| `medical_records` | `patient_phone` (blind, shared `phone` domain) | `facility_id`, `queue_number`, `formatted_number` (the public queue label), `visit_time`, `signature` — already an HMAC keyed by `SIGAP_SIGNING_SECRET` in the engine, not a plain hash, so it does not leak the phone |
| `notification_outbox` | `recipient_contact_hash` is now HMAC under the notify subkey, `recipient_contact_hash_kid` names the key generation | `recipient_contact_masked` (display mask), subject/body (digit-denial checked), status/timestamps — operational shape. NULL kid = legacy plain-SHA-256 row (below) |

Notes are sealed even though they look operational: citizens type
anything into them, including symptoms and family details.

The plaintext columns still exist, nullable, for exactly one purpose:
rows written before 0024, which the backfill seals and then nulls.
New application writes **never** populate them. Reads prefer
ciphertext; a legacy plaintext value is read only when its ciphertext
is absent (pre-backfill row), and a present-but-undecryptable
ciphertext is an error, never a fallback to the plaintext beside it.
Dropping the plaintext columns is a later migration, after a deploy
proves zero plaintext remains.

## Format (byte-exact, for reimplementation)

Master key: 32 random bytes in a mode-0600 file:

```
SIGAP-FIELD-KEY-V1
<base64 standard encoding of the 32 bytes>
```

Four subkeys are derived with HMAC-SHA256 domain labels, so the
blind-index key is never the encryption key and the kid reveals
nothing about either:

- encryption key = `HMAC-SHA256(master, "sigap.fieldcrypto.enc.v1")`
- blind key = `HMAC-SHA256(master, "sigap.fieldcrypto.blind.v1")`
- notify key = `HMAC-SHA256(master, "sigap.fieldcrypto.notify.v1")` (slice 2)
- `kid` = first 32 hex chars of `HMAC-SHA256(master, "sigap.fieldcrypto.kid.v1")`

Envelope (stored in `*_enc` columns):

```
sigap-fc1.<kid>.<base64url(nonce || ciphertext || GCM tag)>
```

AES-256-GCM under the encryption subkey, 12-byte random nonce,
additional authenticated data `sigap.fieldcrypto.v1|<table>|<column>`
— a ciphertext copied into another column does not decrypt.

Blind index (stored in `*_blind` columns):

```
v1:<kid>:<hex HMAC-SHA256(blind key, "sigap.blind.v1|<domain>|<normalised value>")>
```

Domains: `phone` (value = canonical +62 form), `checkin_code` (value =
folded code: upper-case, `0→O`, `1→I` — the same fold the plaintext
lookup used, so confusable spellings share an index and the caller
decrypts candidates and resolves exact-then-folded, ambiguity failing
closed exactly as before). `medical_records.patient_phone_blind` uses
the same `phone` domain as `patients.phone_blind`, so visit-history
lookup by phone matches across tables; its envelope still seals under
its own AAD (`medical_records|patient_phone`), so a patients envelope
cannot be replayed into it.

Notification contact hash (slice 2), stored as 32 raw bytes in
`recipient_contact_hash` with the kid beside it:

```
HMAC-SHA256(notify key, "sigap.notify.v1|" + normalised contact)
```

Normalisation is `notification.normaliseForHash` (local subscriber
digits for phones, lower-cased email) — unchanged from the plain
SHA-256 it replaces, so dedup semantics survive; only the keying
changed. The notify subkey is separate from the blind subkey, so a
contact hash can never be confused with a blind index of the same
number. `TestEnvelope_Vector` also pins this hash byte-for-byte.

`TestEnvelope_Vector` in `fieldcrypto_test.go` pins kid, envelope and
both blind indexes byte-for-byte against a published test key derived
from a public label. That key is reproducible by anyone and must never
be used for real data; real keys come from `keygen` and never enter
this repo, chat, tickets, logs, or the database.

Uniqueness moved to the blind index: `uq_patients_phone_blind`
(partial unique) and `uq_active_booking_per_patient_day` recreated on
`patient_phone_blind` (same name, so duplicate-booking classification
is unchanged). The old `UNIQUE(patients.phone)` stays during the
transition so pre-backfill rows keep their guarantee; NULLs do not
collide.

## Keys

- One active key per instance (the design's per-facility keys slot into
  the same shape: one ring per facility process). The API is the only
  process that reads it. The queue engine never sees the key: the Go
  API seals name/phone and sends envelopes + blind index over gRPC;
  the engine stores them opaque. Web and Postgres never see it either.
- Configuration: `SIGAP_FIELD_KEY_FILE` (active),
  `SIGAP_FIELD_RETIRED_KEY_FILES` (comma-separated decrypt-only files).
  Paths only — key material never travels in environment variables.
- A key file readable by group/others is refused at load. In
  non-local environments the API refuses to start without a readable
  key; in local dev the affected endpoints fail closed per request.
- Production key creation is an operator action on the host, by/with
  the owner, exactly like the node-seal key. The private material must
  never travel through chat or tickets:

```sh
field-encrypt keygen -out /home/fikri/sigap-tools/field.key
# prints ONLY the kid; the file is mode 0600, keygen refuses overwrite
```

  The API container needs the file online, so it is bind-mounted
  read-only into the `api` service only (operator overlay compose),
  e.g. `/home/fikri/sigap-tools/field.key:/run/secrets/sigap-field.key:ro`
  with `SIGAP_FIELD_KEY_FILE=/run/secrets/sigap-field.key`. That is
  the same trust boundary as the node-seal private key (host file,
  0600, off-database), widened by exactly one container — the one that
  must decrypt to serve patients. Engine, web and Postgres mounts do
  not include it. Whoever can read the host file or exec into the API
  container can decrypt; protect both accordingly.

### Rotation

1. `keygen` a new key file (new path; never overwrite).
2. Restart the API with the new file as `SIGAP_FIELD_KEY_FILE` and the
   old file in `SIGAP_FIELD_RETIRED_KEY_FILES`. Old rows decrypt under
   the retired key; new rows seal under the new kid; phone/check-in
   lookup computes blind candidates under every ring key, so search
   keeps working before reindexing.
3. Run `field-encrypt backfill -reencrypt`: every envelope is
   re-sealed under the active key and every blind index rewritten.
4. `field-encrypt verify` with only the new key configured; when it
   passes, remove the retired file from the environment and archive
   or destroy it per the facility's key-retention decision.

Until step 3 completes, the retired key must be kept: dropping it
early makes pre-rotation rows unreadable, and the API fails those
reads closed rather than guessing.

### Key loss and compromise — stated plainly

- **Lost key = lost data.** There is no recovery path, no escrow, and
  no plaintext fallback by design. Back the key file up separately
  from the database backup (a backup containing both is plaintext with
  extra steps), and test that the backup copy loads.
- **Compromised key = every sealed field readable** to whoever holds
  both the key and a database copy. Rotate immediately (above),
  re-encrypt, and treat it as a personal-data breach for notification
  purposes (UU PDP: 3×24 hours). Blind indexes under a compromised
  key also allow confirming guessed phone numbers; reindexing under
  the new key closes that.

## Backfill and verification

```sh
DATABASE_URL=... SIGAP_FIELD_KEY_FILE=/path/field.key field-encrypt backfill
DATABASE_URL=... SIGAP_FIELD_KEY_FILE=/path/field.key field-encrypt verify
```

Backfill seals legacy plaintext row by row and nulls the plaintext in
the same UPDATE that stores the ciphertext — only after decrypting the
new envelope back and comparing it with the plaintext it replaces.
Each row commits on its own: the run is idempotent (a second run seals
nothing) and resumable (a crash or a bad row leaves finished rows
finished; fix the cause and re-run). A row whose existing ciphertext
decrypts to something other than the plaintext beside it stops the run
and is left untouched — sealing over a discrepancy would destroy the
evidence. Reports carry counts, kids and row ids only, never values.

`verify` proves the deploy gate: zero plaintext remaining in every
sealed column, every envelope decrypts under the configured ring, and
every blind index matches its decrypted value (a retired-kid index
passes; a wrong one does not). Exit 1 means do not start the new API.

Slice 2 adds the legacy notification-hash rehash to `backfill`: rows
with `recipient_contact_hash_kid IS NULL` (plain SHA-256) are upgraded
only where the source provably survives — a patient row linked to an
appointment whose sealed phone decrypts and whose legacy hash equals
the stored hash. The raw contact was never stored, so rows without
that proof (staff email, unlinked, mismatched) cannot be rehashed by
any tool: backfill counts them (`notify_legacy_remaining`), `verify`
reports them (`legacy_notify_hashes`) without blocking the deploy —
blocking would brick the upgrade without making those rows safer —
and they stay guessable from a dump until the rows are deleted.
Deleting or ageing out old outbox rows is the only way that count
reaches zero; that retention decision is the operator's, recorded
here so the residue is a choice, not a surprise. Rotation does not
rewrite keyed contact hashes (the contact is not stored to recompute
from, except via the same appointment proof); the kid column records
which generation produced each hash, and nothing queries by hash, so
a retired-kid hash is inert — still unguessable without that key.

## Deploy order for 0024 (next deploy, not this PR)

Order is load-bearing. The new API writes sealed-only rows the old API
cannot read, and backfill nulls plaintext the old API needs.

1. Backup first (next suffix in sequence: `aj`), database and the
   pre-deploy state, as for any deploy.
2. Migrator one-off (schema 23 → 24). The old API keeps running
   against the widened schema during this step; nothing it writes is
   refused (plaintext columns are nullable, form checks accept the
   legacy shape).
3. Operator creates the production field key on the host (above),
   bind-mounts it read-only into the `api` service, sets
   `SIGAP_FIELD_KEY_FILE`. Key material never passes through chat.
4. Stop the old API (or drain bookings), run
   `field-encrypt backfill`, then `field-encrypt verify` — it must
   exit 0 with zero plaintext remaining before proceeding.
5. Start the new API + engine build. Confirm the boot log line
   `field encryption enabled` with the expected active kid, then book
   a synthetic appointment and check in by code as a smoke test.
6. Record kid, backfill counts and verify output in the ops log.

**Rollback, honestly:** before step 4, rollback is the old build
against the widened schema. After backfill has nulled plaintext,
rolling the API back is **not** possible — the old build cannot read
sealed rows. Rollback then means restore the `aj` backup (and accept
losing bookings made after it), or fix forward. Decide with that on
the table, not after.

## Deploy order for 0025 (slice 2, next deploy)

Same shape as 0024, plus the backup key. The field key already exists
from slice 1; the age backup identity is new.

1. Backup first (next suffix in sequence: `ak`), database and the
   pre-deploy state, as for any deploy.
2. Operator creates the age backup identity by/with the owner
   (`age-keygen` on the owner's machine, never through chat), stores
   the private identity off-host (password manager / offline copy),
   and installs only the public recipient on the VPS:
   `SIGAP_BACKUP_AGE_RECIPIENT` + `SIGAP_BACKUP_REQUIRE_ENCRYPTION=1`
   in `/etc/sigap/backup.env`, `age` binary present. Run one backup
   and one restore drill into a scratch database before proceeding —
   the drill is the proof the identity copy works. **Lost age
   identity = unreadable backups**, no recovery path.
3. Migrator one-off (schema 24 → 25). The old API/engine keep running
   against the widened schema; nothing they write is refused.
4. Stop the old API + engine (or drain bookings), run
   `field-encrypt backfill` (seals `medical_records`, rehashes
   provable legacy notification hashes), then `field-encrypt verify`
   — exit 0 with zero plaintext before proceeding. Record
   `notify_legacy_remaining` / `legacy_notify_hashes` in the ops log;
   that residue is expected, not a failure.
5. Start the new API + engine build. Smoke test: book a synthetic
   appointment, check in by code, confirm the new `medical_records`
   row carries `patient_phone_enc`/`patient_phone_blind` and NULL
   plaintext, and the confirmation outbox row carries a non-NULL
   `recipient_contact_hash_kid`.
6. Confirm the next scheduled backup lands as `.dump.age` (local +
   R2). Legacy plaintext backups expire under the existing 14-day
   retention; until the last one ages out they are still patient
   data — do not extend their life, and do not delete them early
   without an owner decision (they are the pre-0025 rollback path).

**Rollback, honestly:** before step 4, rollback is the old build
against the widened schema. After backfill has nulled
`medical_records.patient_phone`, the old engine build cannot write
history rows the new schema accepts as sealed and the old API writes
guessable notification hashes again — rollback then means restore
the `ak` backup (accepting loss of bookings after it) or fix
forward. Restoring `ak` itself needs the age identity if that backup
was taken encrypted.

## Patient identity unification (slice 3, migration 0026)

Before this slice there were three unconnected patient representations:
`patients` (by phone), the inline sealed name/phone on `appointments`,
and the `app_users` citizen account linked by
`appointments.patient_account_id` (0014). `medical_records` and
`patient_consents` were tied to a person only by the phone blind
index. Migration 0026 gives all three tables a real
`patient_id UUID REFERENCES patients(id) ON DELETE RESTRICT` (the same
delete posture as `queue_tickets.patient_id`: history cannot be
deleted out from under a patient row), one index each.

**NULL is a permanent, honest state, not only a transition.** A row
whose phone blind index matches no patient — the person booked but
never checked in or walked in, so no `patients` row was ever minted —
or matches ambiguously stays `patient_id NULL`: "not proven to belong
to a `patients` row", exactly as `patient_account_id` NULL means
anonymous. There is no NOT NULL migration planned on top of guessed
links; one would require every legacy NULL resolved by an operator
decision first.

**New writes always fill `patient_id`:**

| Path | How |
|---|---|
| Citizen booking + admin create (shared `createAppointmentRecord`) | The `patients` row is resolved-or-minted by phone blind index **inside the booking transaction**; appointment and consent are stamped with it. A failed booking leaves no orphan patient. First recorded name still wins (P-17) — it is now recorded at booking instead of check-in. |
| Walk-in + check-in (queue engine) | The engine already resolves the patient for the ticket in its transaction; it now stamps that `patient_id` on the `medical_records` row it writes (sealed and legacy branches alike). `queue_tickets.patient_id` already existed (0001). |
| Anonymous claim (code + phone proof) | The verified claim resolves-or-mints the patient from the **proven** phone and stamps `patient_id` on the appointment (atomically with `patient_account_id`, `COALESCE` so an existing link is never re-pointed) and on its consent row. A denied claim stamps nothing. |
| Consent grant | Written in the booking transaction with the same `patient_id` as the appointment. Withdrawal changes no identity columns. |

**`app_users` ↔ `patients`:** there is deliberately **no**
`app_users.patient_id` column and no linking by email or name — the
sign-up provisioning hook already refuses email linking as an
account-takeover vector, and this slice does not reintroduce it. The
proven link is the pair of FKs on one appointment row:
`patient_account_id` (authenticated booking, or claim proof) next to
`patient_id` (same booking, or the same claim proof). An account with
no claimed/authenticated appointment has no proven patient link, and
the system says so by absence rather than guessing one.

**Inline fields are transition shape, declared:** the sealed inline
name/phone/check-in code on `appointments` stay written and read —
they are the check-in/claim proof surface and the pre-0026 rows'
identity evidence. Dropping them is a later migration after a deploy
proves every row linked or honestly NULL; nothing was silently
removed in this slice. NIK is still not collected anywhere.

### Linking legacy rows (backfill)

`field-encrypt backfill` now ends with the identity link step (after
sealing, so every row that can carry a blind index does; linking
itself needs no key — it compares blind indexes already stored and
decrypts nothing). The rule is exact-one:

- blind index matches **exactly one** `patients` row → linked;
- **zero** matches → stays NULL, counted `no_match`. The linker never
  mints a patient from a sealed name; the person links themselves
  through the next booking/check-in/claim write path;
- **more than one** match → stays NULL, counted `ambiguous`. The
  partial unique index `uq_patients_phone_blind` makes this
  impossible in a healthy database; the rule holds anyway, because
  guessing which same-number patient a visit belongs to is how one
  person's history lands on another's record;
- **no blind index** (seal backfill has not reached the row) → stays
  NULL, counted `no_blind` — sealing, not identity, is the blocker;
- already-linked rows are **never re-pointed**, even if a duplicate
  patient appears later.

Each table links in one atomic `UPDATE ... WHERE patient_id IS
NULL`: a crash rolls that table back whole, finished tables stay
finished, re-running links only what is still NULL (idempotent,
resumable). Reports are counts only.

`field-encrypt verify` prints the link state per table
(`linked / linkable / ambiguous / no_match / no_blind`, plus
`duplicate_patient_blinds`) and warns about the residue — reported,
**never blocking**, the same posture as legacy notification hashes:
ambiguous/no-match rows legitimately stay NULL, and blocking the
deploy on them would brick the upgrade without linking anything.

### Duplicate patients: detection and the operator merge procedure

Duplicates by blind index cannot be created while
`uq_patients_phone_blind` holds, and every write path resolves by
blind index before minting, so new duplicates should not occur.
Detection is the `duplicate_patient_blinds` count in verify (expect
0) plus the `ambiguous` link counts. **Merging is never automatic.**
If duplicates are ever found (index dropped/bypassed, pre-0024
plaintext-spelling duplicates sealed into two rows, manual data
surgery), the operator procedure is:

1. Stop writes (drain bookings/check-ins) and take a backup.
2. Identify the duplicate set by blind index (counts/ids only in
   tickets and logs; decrypt names only in the operator session that
   needs them, never into chat).
3. Decide the surviving row with the facility: earliest created,
   most history, correct name spelling — a human decision recorded
   in the ops log with both ids.
4. Re-point `appointments`, `medical_records`, `patient_consents`
   and `queue_tickets` from the losing id to the survivor in one
   transaction; verify row counts before/after match.
5. Delete the losing `patients` row (RESTRICT FKs prove nothing
   still points at it), restore `uq_patients_phone_blind` if it was
   dropped, re-run `field-encrypt backfill` (links any ambiguous
   residue) and `verify` — `duplicate_patient_blinds` and
   `ambiguous` must read 0 before reopening writes.

No code in this slice performs steps 3–5 silently; a future merge
tool, if ever built, must keep the human decision and the count
proof.

### Deploy order for 0026 (slice 3, next deploy)

1. Backup first (next suffix in sequence: `al`), database and the
   pre-deploy state, as for any deploy.
2. Migrator one-off (schema 25 → 26). The old API/engine keep
   running against the widened schema; the new columns are nullable
   and nothing they write is refused (their rows simply carry
   `patient_id` NULL until the backfill or a claim links them).
3. Stop the old API + engine (or drain bookings), run
   `field-encrypt backfill` (seals any residue, rehashes, then links
   `patient_id` exact-one), then `field-encrypt verify` — exit 0,
   and record the identity counts (`linked / ambiguous / no_match /
   no_blind / duplicate_patient_blinds`) in the ops log. Non-zero
   ambiguous/no-match is expected residue, not a failure; non-zero
   `duplicate_patient_blinds` or `no_blind` means stop and resolve
   before proceeding.
4. Start the new API + engine build. Smoke test: book a synthetic
   appointment and confirm appointment + consent carry the same
   non-NULL `patient_id`; check in (or walk in) and confirm the new
   `medical_records` row carries that `patient_id`; claim an
   anonymous synthetic appointment and confirm both
   `patient_account_id` and `patient_id` are stamped.
5. Record backfill/verify output in the ops log.

**Rollback, honestly:** before step 3, rollback is the old build
against the widened schema (extra nullable columns are inert). After
the new build has written rows, rolling back to the old build loses
nothing structurally — old code ignores `patient_id` — but new
bookings made under the old build again carry NULL until the next
backfill/claim, and the identity counts will show it. Restoring the
`al` backup is only needed if the migration itself must be undone,
at the usual cost of bookings made after it.


## External identifiers (slice 4, migration 0027)

`external_identifiers` is the mapping table SATUSEHAT onboarding will
need (design §3d: NIK → Nomor IHS via the Master Patient Index),
created and reviewed **empty**, before any real value exists:

| Column | Shape |
|---|---|
| `patient_id` | UUID FK → `patients(id)` `ON DELETE RESTRICT` |
| `system` | internal code `nik` \| `ihs_number` (CHECK). FHIR URI mapping lives in code/docs, not stored data: `nik` → `https://fhir.kemkes.go.id/id/nik`; the `ihs_number` FHIR system URI is confirmed against the SATUSEHAT sandbox at onboarding, not guessed into data now |
| `value_enc` | `sigap-fc1` envelope, AAD `external_identifiers\|value`; shape CHECK refuses plaintext |
| `value_blind` | keyed HMAC blind index, domain `external_identifier` over `system\|normalised` (spaces/hyphens stripped, upper-cased — `NormalizeExternalIdentifier`) |
| `verification_status` | `unverified` \| `verified` (`verified_at` set, CHECK-enforced pair) \| `rejected` |
| `source` | `satusehat` \| `operator` \| `import` (CHECK) |
| `created_at` / `updated_at` | timestamps |

Uniqueness is partial (`WHERE verification_status <> 'rejected'`):
`UNIQUE(system, value_blind)` — the same NIK/IHS can never point at
two patients — and `UNIQUE(patient_id, system)` — one live value per
system per patient. A `rejected` row is kept for the record and
blocks neither, so a corrected value can replace it.

**There is no write path in this slice — deliberately.** No public
UI, no endpoint, no CLI command records an identifier; NIK is not
collected until a facility actually connects to SATUSEHAT (the
standing decision), and collecting it earlier would be liability
without a purpose. What exists is the sealing contract the future
bridge writer must use (`fieldcrypto.SealExternalIdentifier`), plus
verify/backfill coverage: `field-encrypt verify` decrypts every row
and checks its blind index (undecryptable/mismatch block, like every
sealed field) and prints counts by system/status — expect all zero
until onboarding — and `field-encrypt backfill -reencrypt` re-seals
identifier rows under the active key during rotation. The future
write path owes, in its own slice: an explicit permission, an audit
action with label + dropdown entry, and the SATUSEHAT verification
flow that moves `unverified` → `verified`.

## Consent hash, grantee, expiry (slice 5, migration 0027)

The ledger used to store only `text_version='v1'` — a label pointing
at wording in the booking form. Now the canonical wording lives in
`apps/api/internal/consent/text.go`, versioned and frozen (a wording
change is a new version key, never an in-place edit; a test pins the
v1 hash), and every new consent row records:

- `text_hash` — SHA-256 hex of the exact canonical bytes for
  `text_version` (v1: `3b177c94c40c0ad10e89f81b795e726f4afc4fb9825e9f58c52d0b63f26bf1e8`).
  An auditor recomputes it from the repo text and proves what was
  agreed. The `consent.granted` audit event carries `text_hash` in
  its metadata too. Unknown versions are refused at validation and
  again at insert — never recorded hash-less.
- `purpose` — already existed (0020); still the single declared
  value `appointment` (process the booking + send reminders). A
  sharing purpose is a future migration + text version.
- `grantee_type` / `grantee_id` — who the consent was granted to:
  `facility` + the facility the booking is with (pair CHECK: both
  set or both NULL).
- `expires_at` — `appointment_time + 30 days`. The purpose is spent
  once the visit is well past; after expiry the notification gate
  refuses appointment sends with `ErrConsentExpired`, exactly as a
  withdrawal refuses with `ErrConsentWithdrawn`. Withdrawal before
  expiry still stops sends immediately; expiry deletes nothing.

**Legacy rows are declared, not repaired.** Consents granted before
0027 keep `text_hash NULL` and `expires_at NULL`: the hash was never
recorded and no expiry was agreed, so neither is reconstructed —
inventing them would falsify the evidence the ledger exists to
provide. Legacy rows are governed by withdrawal only (the gate never
expires a NULL). `grantee_*` is the one backfill, because it is
provable rather than guessed: migration 0027 sets it from
`appointments.facility_id` for every existing row. `field-encrypt
verify` prints the residue (`consents: total / with_text_hash /
legacy_no_text_hash / legacy_no_expiry / no_grantee / expired /
withdrawn`) and notes the legacy count — reported, never blocking,
the same posture as legacy notification hashes and unlinked
`patient_id` rows. The legacy counts only fall as old appointments
age out of the ledger's relevance; they are not a deploy gate.

### Deploy order for 0027 (slices 4+5, next deploy)

1. Backup first (next suffix in sequence: `am`), database and the
   pre-deploy state, as for any deploy.
2. Migrator one-off (schema 26 → 27). Creates the empty
   `external_identifiers` table, adds the nullable consent columns,
   and backfills `grantee_*` from `appointments.facility_id`. The
   old API keeps running against the widened schema; its consent
   rows are simply legacy-shaped (NULL hash/expiry, grantee filled
   only by a later re-run of the migration's UPDATE or not at all —
   `no_grantee` in verify shows them).
3. Stop the old API + engine (or drain bookings), run
   `field-encrypt backfill` (seals any residue, rehashes, links
   `patient_id`), then `field-encrypt verify` — exit 0, and record
   the new lines in the ops log: `external_identifiers:` (expect
   `total=0` — anything else means a write path appeared that this
   slice did not ship; stop and investigate) and `consents:`
   (`legacy_no_text_hash` = pre-0027 grants, expected non-zero;
   `no_grantee` should be 0 unless appointments were deleted).
4. Start the new API build (engine unchanged by this slice). Smoke
   test: book a synthetic appointment and confirm its consent row
   carries `text_hash` = the pinned v1 hash, `grantee_type='facility'`
   with the booked facility, `purpose='appointment'`, and
   `expires_at` = appointment + 30 days; withdraw it from the status
   page and confirm `withdrawn_at` is set; confirm
   `external_identifiers` is still empty.
5. Record backfill/verify output in the ops log.

**Rollback, honestly:** before step 4, rollback is the old build
against the widened schema (new table empty, new columns nullable
and inert; the grantee backfill is additive). After the new build
has written consents, rolling back to the old build loses nothing
structurally — old code ignores the new columns and its gate ignores
expiry, so sends for expired consents would resume under the old
build until the new build returns; new bookings under the old build
again carry NULL hash/expiry and join the legacy count. Restoring
the `am` backup is only needed if the migration itself must be
undone, at the usual cost of bookings made after it.


## Fase 3 slice plan

1. **Done (slice 1):** field-encryption foundation + blind index
   (patients / appointments / patient_consents), backfill + verify
   CLI, rotation.
2. **Done (slice 2):** `medical_records` sealing + keyed notification
   hashes + encrypted backups (age, client-side, before they leave
   the host).
3. **Done (slice 3):** patient identity unification — `patient_id` FK
   on appointments / medical_records / patient_consents, exact-one
   blind-index backfill, every write path stamps it, proven-only
   app_users link, operator duplicate-merge procedure.
4. **Done (slice 4):** `external_identifiers` table, sealed + blind
   indexed, empty until SATUSEHAT onboarding gives it real values;
   no write path yet.
5. **Done (slice 5):** consent text hash + purpose/grantee/expiry
   (the ledger records what was agreed, not only a version label);
   legacy rows declared, never reconstructed.
6. **Done (slice 6):** internal TLS verification (web→API HTTPS,
   API→engine gRPC mTLS, DB `verify-full`, internal CA, fail-closed
   guards) + written DPIA — [internal-tls.md](internal-tls.md),
   [dpia.md](dpia.md).
