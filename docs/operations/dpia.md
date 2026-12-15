# DPIA — Data Protection Impact Assessment (UU PDP Pasal 34)

Fase 3 slice 6. This document is the written assessment design §3f and
Fase 3 require before real patient data enters SIGAP at scale. It states
what is processed, why, on what legal basis, what can go wrong, what is
already mitigated **and live**, and what risk remains. It is an
engineering assessment, not legal advice; the retention/erasure policy in
§7 is explicitly reserved as a decision for the owner/faskes with legal
counsel, and is **not** decided by this document.

Status at writing: schema 27 live; Fase 3 slices 1–5 live (field
encryption, encrypted medical-record phone, age-encrypted backups, audit
verify/checkpoint cron, unified patient identity, empty
`external_identifiers`, consent text hash). Slice 6 (this change) adds
internal transport TLS. **NIK is not collected anywhere. SATUSEHAT is not
connected. SIGAP is not yet an RME system and must not claim RME
compliance.**

## 1. What data, whose, where

| Category | Examples (tables) | Sensitivity |
|---|---|---|
| Patient identity | name, phone, gender, date of birth (`patients`, sealed AES-256-GCM + HMAC blind index) | Specific personal data — health-adjacent identity (UU PDP Pasal 4 ayat 2) |
| Visit/appointment | facility, service unit, practitioner, time, status, check-in code, free-text notes (sealed), queue ticket (`appointments`, `queue_tickets`) | Health data: reveals a person sought care, where, when; notes may contain symptoms |
| Visit history | phone (sealed), facility, queue number, visit time, HMAC signature (`medical_records`) | Health data |
| Consent ledger | phone (blind index), purpose, text version+hash, grantee, expiry, withdrawal (`patient_consents`) | Evidence record |
| External identifiers | system, sealed value, verification status (`external_identifiers`) — **empty, no write path** until SATUSEHAT onboarding | Future: IHS/NIK-derived identifiers |
| Staff identity | email, display name, roles/permissions, facility scope (`app_users`, RBAC tables, Better Auth `auth` schema incl. sessions) | General personal data |
| Audit trail | actor, action, resource, facility, request id, hashed IP/UA, metadata, hash chain (`audit_events`, `audit_checkpoints`) | Accountability record; metadata must never carry patient plaintext |
| Notifications | masked contact, keyed contact hash, template subject/body, delivery attempts (`notification_outbox` etc.) | Contact data, minimised by masking |
| Operational | facilities, schedules, bed counts, practitioners (professional identity) | Mostly non-personal / professional |

Processing locations: one self-hosted VPS (Docker Compose: web, Go api,
Rust engine, Postgres), age-encrypted backups off-host (R2), public edge
TLS via Traefik. No analytics/advertising processors. Notification
delivery (email/SMTP provider) is the only external processor that sees
contact-adjacent data, and only masked/templated content.

## 2. Purposes

1. Queueing and appointment booking at a faskes (generate number, check
   in, call, complete) — the core service the patient asks for.
2. Visit history ("health wallet") for the patient.
3. Facility operations: schedules, beds, practitioner catalog, admin.
4. Accountability: who accessed/changed what (audit chain + checkpoints).
5. Notifications the patient consented to (appointment reminders).
6. Future, not yet active: SATUSEHAT interoperability (Fase 4–5), which
   will require its own DPIA revision before any data flows.

No secondary use: no marketing, no profiling, no sale/sharing of patient
data, no patient data on any public ledger (only hashes of audit heads
are ever published — design §2).

## 3. Legal basis

- **UU 27/2022 (UU PDP).** Health data is *data pribadi spesifik*
  (Pasal 4 ayat 2). Processing rests on patient consent for booking/
  notifications (explicit, purpose-bound, withdrawable — consent ledger
  with text hash, purpose, grantee, expiry) and on the faskes' legal
  obligations for care records. Security duties Pasal 35–39 (encryption,
  access control, integrity) are addressed in §5. This DPIA satisfies
  the Pasal 34 assessment duty for high-risk processing. Breach
  notification Pasal 46: 3×24 hours to subjects + regulator — the
  runbook duty exists; the contact/decision chain must be named by the
  faskes before go-live with real patients (§6).
- **Permenkes 24/2022 (RME), UU 17/2023, PP 28/2024.** Electronic medical
  records are mandatory for fasyankes, must connect to SATUSEHAT, the
  system must be registered, and records are retained **≥25 years** from
  the last visit (Pasal 39). SIGAP today is a queueing/appointment system
  with a visit-history table, **not** a registered RME: it does not hold
  clinical content (diagnosis, treatment) and is not SATUSEHAT-connected.
  The moment a faskes uses SIGAP as (part of) its RME, the full RME
  burden — registration, SATUSEHAT, 25-year retention — attaches. That
  positioning decision is the owner's/faskes' (design §5), and this DPIA
  must be revised then.
- **Data subject rights (UU PDP):** access, correction, erasure,
  objection, withdrawal of consent. Correction/access are served through
  the faskes operator + patient portal; erasure collides with retention
  duties — §7.

## 4. Risks (before mitigation)

1. **Database/backup theft** → full patient list (name+phone+DOB+visit
   history) for phishing, fraud, extortion, stigma.
2. **Network interception inside the stack** → plaintext name/phone on
   web→api and api→engine hops; impostor container answering as
   postgres/engine.
3. **Insider / over-broad staff access** → browsing patients outside
   one's facility or role.
4. **History rewriting** → altering visit/audit records to hide access
   or falsify attendance.
5. **Identifier linkage** → phone-number dictionary attack on plain
   hashes; future NIK/IHS linkage across systems.
6. **Notification leakage** → contact/body exposure via provider or
   outbox table.
7. **Key loss** → field key, age identity, node seal key, internal CA:
   loss = unreadable data/backups or forced re-issuance.
8. **Retention/erasure conflict** → deleting what must be kept 25 years,
   or keeping what a patient lawfully asked to erase.
9. **Availability** → single VPS; ransomware/host loss without restorable
   backup stops faskes operations.

## 5. Mitigations already live (slices 1–5 + Fase 1–2) and this slice

- **Field encryption:** name/phone/gender/DOB, appointment identity,
  notes, check-in code, consent phone, medical-record phone are
  AES-256-GCM envelopes; lookup/uniqueness via keyed HMAC blind indexes
  (no plain SHA-256 of phone numbers). Key file mode 0600, mounted into
  the api only; non-local boot refuses without it. A stolen dump/backup
  without the key reveals no sealed field.
- **Backups:** age-encrypted client-side before storage/upload
  (recipient-only on host), checksum, retention window, restore drill
  documented; plaintext legacy dumps expire on the same schedule.
- **Audit integrity:** hash-chained `audit_events` (v2), append-only
  posture, scheduled verify (03:47 WIB) and signed checkpoints (04:17
  WIB); only head hashes leave the system.
- **Access control:** deny-by-default router, RBAC + facility/org scope
  resolved server-side, dev-identity paths refused outside local,
  loopback-only host ports in production overlays, edge TLS.
  (Admin 2FA is deliberately off by owner decision — recorded here as an
  accepted risk, §6, not re-litigated.)
- **Consent:** ledger with purpose/grantee/expiry/withdrawal and a hash
  of the exact consent text; notification consent gate + masking +
  keyed contact hashes.
- **Identity unification:** one `patients` row per person
  (`patient_id` FK), `external_identifiers` present but empty — no NIK
  collected before there is a lawful, encrypted path for it.
- **Transport (this slice):** internal CA; web→api HTTPS verified,
  api→engine gRPC mTLS, all Postgres paths `verify-full`; fail-closed
  boot guards; per-service key isolation. Details + honest residue in
  [internal-tls.md](internal-tls.md).
- **Minimisation:** no NIK, no clinical content, no analytics; audit
  metadata sanitised; checkpoint/anchor payloads contain hashes only.

## 6. Residual risks (accepted or owned, not hidden)

1. **Running-system compromise** (api container/host root) still sees
   plaintext in memory and holds the field key. TLS + field encryption
   bound network/dump exposure, not host compromise. Mitigation is
   host hardening + least privilege + monitoring — an operations duty.
2. **web→api is server-auth TLS, not mTLS** (internal-tls.md residue);
   request auth remains the gate.
3. **Admin 2FA off** by explicit owner decision; a stolen admin session/
   password is a full-access event. Revisit before real-patient scale.
4. **Single-node availability** and backup-identity custody: lost age
   identity = unreadable backups; restore drills are the control.
5. **Legacy plaintext residues:** pre-0024 plaintext columns exist until
   the drop migration proves zero remain; legacy notification rows may
   keep plain-SHA-256 contact hashes until deleted; legacy plaintext
   backups until retention expiry.
6. **Breach-notification readiness:** Pasal 46's 3×24h clock needs a
   named decision-maker + subject-contact path at the faskes; not yet
   exercised in a drill.
7. **Certificate expiry** fails closed by design; the rotation reminder
   (internal-tls.md) is the control against self-inflicted outage.
8. **SATUSEHAT/RME transition** will change the risk profile entirely
   (NIK/IHS, clinical data, national exchange) — new DPIA revision is a
   hard gate before Fase 5.

## 7. Erasure vs ≥25-year retention — decision reserved

UU PDP grants erasure; Permenkes 24/2022 requires RME retention ≥25
years; the audit chain must not be rewritten. These three pull against
each other, and **this document does not resolve them**. The design
separates content from proof (audit rows hold labels+hashes, not record
content, so erasing content need not break the chain), but the policy —
what is erased, what remains as hash/label, who approves, how backups
age out erased data, what patients are told — must be decided in writing
by the owner/faskes with legal counsel **before real patient data is
processed at scale**, and before any SATUSEHAT connection. Until that
decision exists, the safe default is: erase nothing that a retention
duty may cover, honour withdrawal of consent for notifications
immediately, and record every erasure request and its handling in the
audit trail.

## 8. Review triggers

Revise this DPIA when any of these change: SATUSEHAT connection, NIK/IHS
collection, clinical content, new external processor, multi-faskes
federation, admin 2FA posture, retention/erasure policy decision, or a
security incident. Owner: SIGAP operator + faskes data controller.
