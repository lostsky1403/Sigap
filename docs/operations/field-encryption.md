# Field-level encryption + blind index — Fase 3 slices 1–2

Fase 3 of the decentralisation design (§3f): patient-identifying columns
stop being plaintext. Migrations `0024_field_encryption.sql` (slice 1)
and `0025_medical_records_encryption.sql` (slice 2), package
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
cover `app_users` identity (later slice) or transport encryption
(slice 6). Slice 2 closed the two slice-1 exclusions —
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
| `patient_consents` | `patient_phone` (blind) | `appointment_id`, `purpose`, `text_version`, `granted_at`, `withdrawn_at`, `withdrawn_via` — the ledger's evidentiary shape (hash of the consent text itself is slice 5) |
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

## Fase 3 slice plan

1. **Done (slice 1):** field-encryption foundation + blind index
   (patients / appointments / patient_consents), backfill + verify
   CLI, rotation.
2. **This slice:** `medical_records` sealing + keyed notification
   hashes + encrypted backups (age, client-side, before they leave
   the host).
3. Patient identity unification (the three representations: patients
   by-phone, inline appointments, app_users account link).
4. `external_identifiers` table, empty until SATUSEHAT onboarding
   gives it real values.
5. Consent text hash (the ledger records what was agreed, not only a
   version label).
6. Internal TLS verification (web→API, API→engine gRPC, DB
   `verify-full`) + written DPIA.
