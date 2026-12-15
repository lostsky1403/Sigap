-- 0025_medical_records_encryption.sql
-- Fase 3 slice 2 (medical_records sealing + keyed notification hashes):
-- docs/operations/field-encryption.md.
--
-- WHY: slice 1 (0024) sealed patients / appointments / patient_consents,
-- but medical_records still linked every visit to a plaintext
-- patient_phone, and notification_outbox.recipient_contact_hash was a
-- plain SHA-256 of the normalised contact — a dictionary attack over
-- the small Indonesian phone-number space recovers the number from any
-- dump. This migration adds the sealed form next to both; the
-- application seals new writes under the field key held OUTSIDE the
-- database, exactly as in slice 1.
--
-- WHAT IS SEALED (and what deliberately is not):
--   medical_records.patient_phone -> patient_phone_enc (AES-256-GCM
--     envelope, AAD medical_records|patient_phone) + patient_phone_blind
--     (keyed HMAC blind index, domain "phone", same index space as
--     patients.phone_blind so a health-wallet lookup by phone matches
--     across tables without plaintext).
--   Staying plaintext, with reasons: facility_id, queue_number,
--     formatted_number (the public queue label printed on the ticket),
--     visit_time (operational lifecycle), and signature — already an
--     HMAC-SHA256 keyed by SIGAP_SIGNING_SECRET in the Rust engine, not
--     a plain hash, so it does not leak the phone to a dump reader.
--   notification_outbox.recipient_contact_hash stays 32 bytes but new
--     rows hold HMAC-SHA256 under a dedicated field-key subkey
--     (domain label sigap.fieldcrypto.notify.v1); the new
--     recipient_contact_hash_kid column names the key generation.
--     NULL kid = legacy row whose hash is still plain SHA-256: the raw
--     contact was never stored, so those rows can only be rehashed when
--     a source survives (appointment-linked patient rows, via the
--     sealed appointment phone — the backfill CLI does exactly that
--     and only after proving the legacy hash matches that source).
--     Rows without a source stay legacy and guessable until deleted;
--     that is stated, not hidden, in the operations doc.
--
-- TRANSITION SHAPE mirrors 0024: patient_phone becomes nullable and
-- stays only for pre-0025 rows, which the operator backfill seals and
-- then nulls after decrypt-verify. New writes NEVER populate it (the
-- Go API seals, the Rust engine stores opaque). Reads of visit history
-- by phone use the blind index; the plaintext phone index goes away.
--
-- No permission keys, no grant changes, no audit action: backfill is an
-- operator CLI action whose own report is the record.
--
-- Deploy order is load-bearing — see docs/operations/field-encryption.md:
-- backup (suffix ak, encrypted) -> this migration -> backfill ->
-- verify plaintext count is zero -> start the new API + engine.
-- Rolling the API/engine back after backfill is NOT possible against
-- nulled plaintext; rollback then means restore the ak backup.

ALTER TABLE medical_records
  ADD COLUMN IF NOT EXISTS patient_phone_enc TEXT,
  ADD COLUMN IF NOT EXISTS patient_phone_blind TEXT;

ALTER TABLE medical_records
  ALTER COLUMN patient_phone DROP NOT NULL;

ALTER TABLE notification_outbox
  ADD COLUMN IF NOT EXISTS recipient_contact_hash_kid TEXT;

-- Shape checks: ciphertext holds only sigap-fc1 envelopes, the blind
-- index only v1:<kid>:<hex>, the phone exists in at least one form,
-- and a hash kid, when present, is a field-key kid (32 hex chars).
-- NULL kid is the explicit legacy marker for plain-SHA-256 hashes.
ALTER TABLE medical_records
  ADD CONSTRAINT medical_records_phone_form_chk
    CHECK (patient_phone IS NOT NULL OR patient_phone_enc IS NOT NULL),
  ADD CONSTRAINT medical_records_enc_shape_chk
    CHECK (patient_phone_enc IS NULL OR patient_phone_enc LIKE 'sigap-fc1.%'),
  ADD CONSTRAINT medical_records_phone_blind_shape_chk
    CHECK (patient_phone_blind IS NULL OR patient_phone_blind ~ '^v1:[0-9a-f]{32}:[0-9a-f]{64}$');

ALTER TABLE notification_outbox
  ADD CONSTRAINT notification_outbox_hash_kid_shape_chk
    CHECK (recipient_contact_hash_kid IS NULL
        OR recipient_contact_hash_kid ~ '^[0-9a-f]{32}$');

-- Blind-index history lookup replaces the plaintext phone index:
-- nothing may search medical_records by plaintext phone any more.
CREATE INDEX IF NOT EXISTS idx_medical_records_phone_blind_time
  ON medical_records (patient_phone_blind, visit_time DESC);
DROP INDEX IF EXISTS idx_medical_records_phone_time;

COMMENT ON COLUMN medical_records.patient_phone_enc IS 'AES-256-GCM envelope (sigap-fc1.<kid>.<payload>) of the canonical +62 phone. Key outside the DB; see docs/operations/field-encryption.md.';
COMMENT ON COLUMN medical_records.patient_phone_blind IS 'Keyed HMAC blind index v1:<kid>:<hex> of the canonical phone (domain phone); visit-history lookup without plaintext.';
COMMENT ON COLUMN notification_outbox.recipient_contact_hash_kid IS 'Field-key kid whose notify subkey produced recipient_contact_hash (HMAC-SHA256). NULL = legacy plain SHA-256 row, guessable until rehashed from a surviving source or deleted.';
