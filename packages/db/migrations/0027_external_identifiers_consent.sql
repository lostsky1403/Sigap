-- 0027_external_identifiers_consent.sql
-- Fase 3 slices 4+5 (external identifiers + consent hash):
-- docs/operations/field-encryption.md.
--
-- WHY (slice 4): SATUSEHAT onboarding (design §3d) identifies a patient
-- by NIK -> Nomor IHS via the Master Patient Index. SIGAP has nowhere
-- to put either value: patients are keyed by phone blind index only.
-- This migration creates the mapping table BEFORE any value exists, so
-- the first real identifier lands in a shape that was reviewed empty:
-- sealed with the fieldcrypto envelope (0024), equality/uniqueness on
-- a keyed blind index, never plaintext. The table is EMPTY after this
-- migration and stays empty in this slice: NIK is still not collected
-- (decision: only when a facility actually connects to SATUSEHAT),
-- there is no public-UI path that writes an identifier, and no
-- operator/endpoint write path either — the sealing helper exists in
-- fieldcrypto for the future SATUSEHAT bridge, and the write path,
-- its permission and its audit action are that slice's decision.
--
-- system holds internal codes, not FHIR URIs, so a URI correction at
-- onboarding is a mapping change, not a data migration:
--   'nik'        -> https://fhir.kemkes.go.id/id/nik (design §3d)
--   'ihs_number' -> Nomor IHS from the Master Patient Index; the exact
--                   FHIR identifier system URI is confirmed against
--                   the SATUSEHAT sandbox at onboarding, not guessed
--                   into stored data now.
-- verification_status: 'unverified' (recorded, not yet proven against
-- the issuing system), 'verified' (proven; verified_at set),
-- 'rejected' (proven wrong; kept for the record, excluded from the
-- uniqueness indexes so a corrected value can replace it).
-- source: where the value came from — 'satusehat' (MPI lookup),
-- 'operator' (facility staff entry under a future permission),
-- 'import' (bulk migration). No source exists yet; the enum is the
-- contract the future write path must pick from.
--
-- Uniqueness is partial (WHERE verification_status <> 'rejected'):
-- one live value per (system, blind index) across all patients — the
-- same NIK/IHS can never point at two patients — and one live value
-- per (patient, system). A rejected row blocks neither.
-- patient_id FK ON DELETE RESTRICT, mirroring 0026: deleting a
-- patient who carries an external identity must fail loudly.
-- Shape CHECKs pin envelope/blind forms so plaintext can never be
-- written into value_enc/value_blind by a buggy writer.
--
-- WHY (slice 5): patient_consents recorded only text_version='v1' —
-- a label, not evidence of WHAT was agreed. New rows now also carry
-- text_hash (SHA-256 hex of the canonical versioned text in
-- apps/api/internal/consent/text.go, byte-exact), grantee_type /
-- grantee_id (who the consent was granted to; today always the
-- facility the booking is with), and expires_at (when the grant
-- lapses; new appointment consents expire 30 days after the
-- appointment, after which the notification gate refuses sends).
-- purpose already existed (0020, CHECK 'appointment') and stays the
-- single declared purpose until a sharing consent exists.
--
-- LEGACY, honestly: rows written before this migration keep
-- text_hash NULL and expires_at NULL — declared legacy, never
-- backfilled with a hash nobody recorded or an expiry nobody agreed
-- to. field-encrypt verify counts them (legacy_consent_no_hash /
-- legacy_consent_no_expiry), non-blocking like the other residues.
-- grantee IS backfilled below, because it is provable, not guessed:
-- the consent was granted for a booking at appointments.facility_id.
-- NULL grantee after this migration therefore means a row whose
-- appointment is gone or a writer that predates the column.
--
-- All new consent columns are nullable so the old API keeps writing
-- against the widened schema during the deploy window (its rows are
-- simply legacy-shaped). No permission keys, no grant changes, no
-- audit action: no new write surface exists in this slice; consent
-- grant/withdraw audit actions already exist.
--
-- Deploy order is load-bearing — see docs/operations/field-encryption.md:
-- backup (suffix am) -> this migration -> field-encrypt backfill ->
-- verify -> start the new API.

CREATE TABLE IF NOT EXISTS external_identifiers (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  patient_id UUID NOT NULL REFERENCES patients(id) ON DELETE RESTRICT,
  system TEXT NOT NULL CHECK (system IN ('nik', 'ihs_number')),
  value_enc TEXT NOT NULL CHECK (value_enc ~ '^sigap-fc1\.[0-9a-f]{32}\..+'),
  value_blind TEXT NOT NULL CHECK (value_blind ~ '^v1:[0-9a-f]{32}:[0-9a-f]{64}$'),
  verification_status TEXT NOT NULL DEFAULT 'unverified'
    CHECK (verification_status IN ('unverified', 'verified', 'rejected')),
  verified_at TIMESTAMPTZ NULL,
  source TEXT NOT NULL CHECK (source IN ('satusehat', 'operator', 'import')),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  CHECK ((verification_status = 'verified') = (verified_at IS NOT NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_external_identifiers_system_blind
  ON external_identifiers (system, value_blind)
  WHERE verification_status <> 'rejected';
CREATE UNIQUE INDEX IF NOT EXISTS uq_external_identifiers_patient_system
  ON external_identifiers (patient_id, system)
  WHERE verification_status <> 'rejected';
CREATE INDEX IF NOT EXISTS idx_external_identifiers_patient_id
  ON external_identifiers (patient_id);

COMMENT ON TABLE external_identifiers IS 'External patient identifiers (Fase 3 slice 4): NIK / Nomor IHS for SATUSEHAT, value sealed with the fieldcrypto envelope + keyed blind index, never plaintext. Empty until a facility connects to SATUSEHAT; no write path exists in this slice and NIK is not collected.';
COMMENT ON COLUMN external_identifiers.system IS 'Internal code: nik (FHIR https://fhir.kemkes.go.id/id/nik) or ihs_number (Nomor IHS, MPI). URI mapping lives in code/docs, not stored data.';
COMMENT ON COLUMN external_identifiers.value_enc IS 'sigap-fc1 envelope (AAD external_identifiers|value). Plaintext identifier is never stored.';
COMMENT ON COLUMN external_identifiers.value_blind IS 'Keyed HMAC blind index, domain external_identifier over system|normalised value. Uniqueness and lookup run on this.';
COMMENT ON COLUMN external_identifiers.verification_status IS 'unverified | verified (verified_at set) | rejected (kept for the record, excluded from uniqueness).';

ALTER TABLE patient_consents
  ADD COLUMN IF NOT EXISTS text_hash TEXT
    CHECK (text_hash IS NULL OR text_hash ~ '^[0-9a-f]{64}$'),
  ADD COLUMN IF NOT EXISTS grantee_type TEXT
    CHECK (grantee_type IS NULL OR grantee_type IN ('facility')),
  ADD COLUMN IF NOT EXISTS grantee_id UUID,
  ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;

-- grantee_type and grantee_id are a pair: both set or both NULL.
-- ADD CONSTRAINT has no IF NOT EXISTS; guard via pg_constraint so a
-- re-run of this file stays a no-op like the rest of the chain.
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'patient_consents_grantee_pair_chk') THEN
    ALTER TABLE patient_consents
      ADD CONSTRAINT patient_consents_grantee_pair_chk
      CHECK ((grantee_type IS NULL) = (grantee_id IS NULL));
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'patient_consents_expiry_after_grant_chk') THEN
    ALTER TABLE patient_consents
      ADD CONSTRAINT patient_consents_expiry_after_grant_chk
      CHECK (expires_at IS NULL OR expires_at > granted_at);
  END IF;
END $$;

CREATE INDEX IF NOT EXISTS idx_patient_consents_expires_at
  ON patient_consents (expires_at) WHERE expires_at IS NOT NULL;

-- Provable backfill only: the grantee of a booking consent is the
-- facility the appointment is with. text_hash and expires_at are
-- deliberately NOT backfilled (see header): legacy rows stay NULL
-- and verify reports them as legacy.
UPDATE patient_consents c
   SET grantee_type = 'facility', grantee_id = a.facility_id
  FROM appointments a
 WHERE a.id = c.appointment_id
   AND c.grantee_id IS NULL;

COMMENT ON COLUMN patient_consents.text_hash IS 'SHA-256 hex of the canonical consent text for text_version (apps/api/internal/consent/text.go), recorded at grant time (Fase 3 slice 5). NULL = legacy row granted before 0027; the hash was never recorded and is never reconstructed.';
COMMENT ON COLUMN patient_consents.grantee_type IS 'Who the consent was granted to: facility (grantee_id = facilities.id). Backfilled for legacy rows from appointments.facility_id, which is provable; NULL only if that appointment is gone.';
COMMENT ON COLUMN patient_consents.grantee_id IS 'Grantee id, interpreted by grantee_type. Pair with grantee_type (both set or both NULL).';
COMMENT ON COLUMN patient_consents.expires_at IS 'When the grant lapses (new appointment consents: appointment_time + 30 days; the notification gate refuses sends after it). NULL = legacy row with no recorded expiry, governed by withdrawal only.';
