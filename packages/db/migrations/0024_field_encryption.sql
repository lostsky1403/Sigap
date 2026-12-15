-- 0024_field_encryption.sql
-- Fase 3 slice 1 (field-level encryption + blind index):
-- docs/operations/field-encryption.md.
--
-- WHY: patient name, phone, gender, date of birth, appointment notes
-- and check-in codes sat in plaintext columns, so any database dump,
-- backup file, or read replica was a full patient list. This migration
-- adds ciphertext + blind-index columns next to them; the application
-- (apps/api/internal/fieldcrypto) seals new writes with AES-256-GCM
-- under a key held OUTSIDE the database, and equality lookup /
-- uniqueness move to keyed HMAC blind indexes.
--
-- WHAT IS ENCRYPTED (and what deliberately is not):
--   patients.full_name / phone / gender / date_of_birth
--   appointments.patient_display_name / patient_phone / checkin_code / notes
--   patient_consents.patient_phone
--   Staying plaintext, with reasons: status, timestamps, facility /
--   service-unit / schedule / account ids (operational routing and
--   lifecycle, needed by every queue/availability query and carrying
--   no patient identity on their own), consent purpose / text_version /
--   granted+withdrawn timestamps (the ledger's evidentiary shape),
--   queue numbers. medical_records.patient_phone and
--   notification_outbox hashes are slice 2; app_users identity is a
--   later slice; NIK is still not collected anywhere.
--
-- TRANSITION SHAPE (honest, not magic): the plaintext columns become
-- nullable and stay for exactly one purpose — rows written before this
-- migration, which the operator backfill CLI (cmd/field-encrypt)
-- seals and then nulls, row by row, only after the ciphertext is
-- verified decryptable. New application writes NEVER populate the
-- plaintext columns. Reads prefer ciphertext; a legacy plaintext value
-- is read only when its ciphertext is absent (pre-backfill row), and a
-- present-but-undecryptable ciphertext is an error, never a fallback
-- to the plaintext beside it. Dropping the plaintext columns entirely
-- is a later migration, after a deploy proves zero plaintext remains.
--
-- UNIQUENESS MOVES TO THE BLIND INDEX:
--   * patients.phone_blind gets a partial UNIQUE index (the old
--     UNIQUE(phone) stays during transition so pre-backfill rows keep
--     their guarantee; NULLs do not collide).
--   * uq_active_booking_per_patient_day is recreated on
--     patient_phone_blind: one active booking per patient per facility
--     per WIB day, enforced on the index value instead of the number.
--     Pre-backfill rows have NULL blind and are outside the index —
--     the deploy order (migrate → keygen → backfill → verify zero
--     plaintext → start new API) closes that window before new
--     bookings are accepted.
--   * checkin_code_blind is indexed for candidate lookup; codes are
--     not unique by constraint today (ambiguity fails closed in the
--     application) and this migration does not invent that constraint.
--
-- SHAPE CHECKS pin the stored forms so a plaintext value can never be
-- written into a ciphertext column by a buggy or rolled-back writer
-- without the database refusing it, and a required field must exist in
-- at least one of its two forms.
--
-- No permission keys, no grant changes, no audit action: backfill is an
-- operator CLI action whose own report is the record (same posture as
-- checkpoint creation in 0023).
--
-- Deploy order is load-bearing — see docs/operations/field-encryption.md:
-- backup → this migration → keygen on the host → backfill → verify
-- plaintext count is zero → start the new API + engine. Rolling the
-- API back after backfill is NOT possible against nulled plaintext;
-- rollback then means restore the backup.

ALTER TABLE patients
  ADD COLUMN IF NOT EXISTS full_name_enc TEXT,
  ADD COLUMN IF NOT EXISTS phone_enc TEXT,
  ADD COLUMN IF NOT EXISTS phone_blind TEXT,
  ADD COLUMN IF NOT EXISTS gender_enc TEXT,
  ADD COLUMN IF NOT EXISTS date_of_birth_enc TEXT;

ALTER TABLE patients
  ALTER COLUMN full_name DROP NOT NULL,
  ALTER COLUMN phone DROP NOT NULL;

ALTER TABLE appointments
  ADD COLUMN IF NOT EXISTS patient_display_name_enc TEXT,
  ADD COLUMN IF NOT EXISTS patient_phone_enc TEXT,
  ADD COLUMN IF NOT EXISTS patient_phone_blind TEXT,
  ADD COLUMN IF NOT EXISTS checkin_code_enc TEXT,
  ADD COLUMN IF NOT EXISTS checkin_code_blind TEXT,
  ADD COLUMN IF NOT EXISTS notes_enc TEXT;

ALTER TABLE appointments
  ALTER COLUMN patient_display_name DROP NOT NULL,
  ALTER COLUMN patient_phone DROP NOT NULL,
  ALTER COLUMN checkin_code DROP NOT NULL;

ALTER TABLE patient_consents
  ADD COLUMN IF NOT EXISTS patient_phone_enc TEXT,
  ADD COLUMN IF NOT EXISTS patient_phone_blind TEXT;

ALTER TABLE patient_consents
  ALTER COLUMN patient_phone DROP NOT NULL;

-- Shape checks: ciphertext columns hold only sigap-fc1 envelopes,
-- blind columns only v1:<kid>:<hex> indexes, required fields exist in
-- at least one form. Gender keeps its plaintext CHECK for legacy rows;
-- the encrypted form is validated by the application before sealing.
ALTER TABLE patients
  ADD CONSTRAINT patients_full_name_form_chk
    CHECK (full_name IS NOT NULL OR full_name_enc IS NOT NULL),
  ADD CONSTRAINT patients_phone_form_chk
    CHECK (phone IS NOT NULL OR phone_enc IS NOT NULL),
  ADD CONSTRAINT patients_enc_shape_chk
    CHECK ((full_name_enc IS NULL OR full_name_enc LIKE 'sigap-fc1.%')
       AND (phone_enc IS NULL OR phone_enc LIKE 'sigap-fc1.%')
       AND (gender_enc IS NULL OR gender_enc LIKE 'sigap-fc1.%')
       AND (date_of_birth_enc IS NULL OR date_of_birth_enc LIKE 'sigap-fc1.%')),
  ADD CONSTRAINT patients_phone_blind_shape_chk
    CHECK (phone_blind IS NULL OR phone_blind ~ '^v1:[0-9a-f]{32}:[0-9a-f]{64}$');

ALTER TABLE appointments
  ADD CONSTRAINT appointments_name_form_chk
    CHECK (patient_display_name IS NOT NULL OR patient_display_name_enc IS NOT NULL),
  ADD CONSTRAINT appointments_phone_form_chk
    CHECK (patient_phone IS NOT NULL OR patient_phone_enc IS NOT NULL),
  ADD CONSTRAINT appointments_checkin_form_chk
    CHECK (checkin_code IS NOT NULL OR checkin_code_enc IS NOT NULL),
  ADD CONSTRAINT appointments_enc_shape_chk
    CHECK ((patient_display_name_enc IS NULL OR patient_display_name_enc LIKE 'sigap-fc1.%')
       AND (patient_phone_enc IS NULL OR patient_phone_enc LIKE 'sigap-fc1.%')
       AND (checkin_code_enc IS NULL OR checkin_code_enc LIKE 'sigap-fc1.%')
       AND (notes_enc IS NULL OR notes_enc LIKE 'sigap-fc1.%')),
  ADD CONSTRAINT appointments_blind_shape_chk
    CHECK ((patient_phone_blind IS NULL OR patient_phone_blind ~ '^v1:[0-9a-f]{32}:[0-9a-f]{64}$')
       AND (checkin_code_blind IS NULL OR checkin_code_blind ~ '^v1:[0-9a-f]{32}:[0-9a-f]{64}$'));

ALTER TABLE patient_consents
  ADD CONSTRAINT patient_consents_phone_form_chk
    CHECK (patient_phone IS NOT NULL OR patient_phone_enc IS NOT NULL),
  ADD CONSTRAINT patient_consents_enc_shape_chk
    CHECK (patient_phone_enc IS NULL OR patient_phone_enc LIKE 'sigap-fc1.%'),
  ADD CONSTRAINT patient_consents_phone_blind_shape_chk
    CHECK (patient_phone_blind IS NULL OR patient_phone_blind ~ '^v1:[0-9a-f]{32}:[0-9a-f]{64}$');

-- Blind-index lookup + uniqueness.
CREATE UNIQUE INDEX IF NOT EXISTS uq_patients_phone_blind
  ON patients (phone_blind) WHERE phone_blind IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_appointments_patient_phone_blind
  ON appointments (patient_phone_blind);
CREATE INDEX IF NOT EXISTS idx_appointments_checkin_code_blind
  ON appointments (checkin_code_blind);
CREATE INDEX IF NOT EXISTS idx_patient_consents_phone_blind
  ON patient_consents (patient_phone_blind);

-- The per-patient-per-day booking guard moves from the plaintext phone
-- to its blind index (same name, so the application's duplicate-booking
-- classification keeps working). The plaintext lookup indexes go away:
-- nothing may search by plaintext phone or code any more.
DROP INDEX IF EXISTS uq_active_booking_per_patient_day;
CREATE UNIQUE INDEX uq_active_booking_per_patient_day
  ON appointments (facility_id, patient_phone_blind, appointment_day(appointment_time))
  WHERE status NOT IN ('cancelled', 'no_show') AND patient_phone_blind IS NOT NULL;

DROP INDEX IF EXISTS idx_appointments_patient_phone;
DROP INDEX IF EXISTS idx_appointments_checkin_code;
DROP INDEX IF EXISTS idx_patient_consents_patient_phone;

COMMENT ON COLUMN patients.phone_enc IS 'AES-256-GCM envelope (sigap-fc1.<kid>.<payload>) of the canonical +62 phone. Key outside the DB; see docs/operations/field-encryption.md.';
COMMENT ON COLUMN patients.phone_blind IS 'Keyed HMAC blind index v1:<kid>:<hex> of the canonical phone; equality lookup + uniqueness without plaintext.';
COMMENT ON COLUMN appointments.checkin_code_blind IS 'Keyed HMAC blind index of the folded check-in code (upper, 0->O, 1->I); candidates are decrypted and resolved exact-then-folded in the application.';
COMMENT ON COLUMN appointments.notes_enc IS 'AES-256-GCM envelope of the booking notes. Notes may contain anything the citizen typed, so they are sealed like identity fields.';
COMMENT ON COLUMN patient_consents.patient_phone_enc IS 'AES-256-GCM envelope of the consent subject phone (canonical +62).';
