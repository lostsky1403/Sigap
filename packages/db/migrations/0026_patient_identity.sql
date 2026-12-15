-- 0026_patient_identity.sql
-- Fase 3 slice 3 (patient identity unification):
-- docs/operations/field-encryption.md.
--
-- WHY: three patient representations existed unconnected — patients
-- (by phone), the inline name/phone sealed on appointments, and the
-- app_users citizen account linked by appointments.patient_account_id
-- (0014). medical_records and patient_consents were tied to a person
-- only by the phone blind index (0024/0025): equality worked, but no
-- foreign key said WHICH patient a visit or a consent belongs to, so
-- nothing stopped the representations drifting apart and every
-- "this patient's history" query was a phone-matching exercise. This
-- migration gives appointments, medical_records and patient_consents
-- a real patient_id FK to patients(id).
--
-- NULLABLE, deliberately and permanently — not only for the backfill
-- window: a legacy row whose phone blind index matches no patient
-- (the person never checked in or walked in, so no patients row was
-- ever minted) or matches ambiguously must stay unlinked rather than
-- be guessed onto somebody's record. NULL means "not proven to belong
-- to a patients row", exactly as patient_account_id NULL means
-- anonymous (0014). New application writes always fill patient_id
-- (booking/admin-create upsert the patient in the booking
-- transaction; the engine already resolves the patient for walk-in /
-- check-in and now stamps it on the medical record; a verified claim
-- fills it when absent), and the operator backfill links legacy rows
-- only where the blind index matches exactly one patient. A future
-- NOT NULL would require every legacy NULL to be resolved by an
-- operator decision first; that is a separate migration, not this one.
--
-- ON DELETE RESTRICT, mirroring queue_tickets.patient_id (0001): a
-- patients row that visits/consents point at cannot be deleted out
-- from under its history. (patient_account_id is SET NULL because
-- deleting a citizen ACCOUNT anonymizes ownership; deleting the
-- PATIENT is a clinical-history decision and must fail loudly.)
--
-- The inline sealed name/phone on appointments stays: it is the
-- transition shape and the check-in/claim proof surface, declared as
-- such in the operations doc — not silently dropped. NIK is still
-- not collected anywhere. No permission keys, no grant changes, no
-- audit action: backfill is an operator CLI action whose own report
-- is the record.
--
-- Deploy order is load-bearing — see docs/operations/field-encryption.md:
-- backup (suffix al) -> this migration -> field-encrypt backfill
-- (seal + link) -> verify -> start the new API + engine.

ALTER TABLE appointments
  ADD COLUMN IF NOT EXISTS patient_id UUID REFERENCES patients(id) ON DELETE RESTRICT;
ALTER TABLE medical_records
  ADD COLUMN IF NOT EXISTS patient_id UUID REFERENCES patients(id) ON DELETE RESTRICT;
ALTER TABLE patient_consents
  ADD COLUMN IF NOT EXISTS patient_id UUID REFERENCES patients(id) ON DELETE RESTRICT;

CREATE INDEX IF NOT EXISTS idx_appointments_patient_id
  ON appointments (patient_id);
CREATE INDEX IF NOT EXISTS idx_medical_records_patient_id
  ON medical_records (patient_id);
CREATE INDEX IF NOT EXISTS idx_patient_consents_patient_id
  ON patient_consents (patient_id);

COMMENT ON COLUMN appointments.patient_id IS 'The patients.id this appointment belongs to (Fase 3 slice 3). Filled on every new write; legacy rows linked by the operator backfill only on an exact-one phone blind-index match. NULL = not proven to belong to a patients row, never a guess. FK ON DELETE RESTRICT.';
COMMENT ON COLUMN medical_records.patient_id IS 'The patients.id this visit belongs to (Fase 3 slice 3), stamped by the queue engine from the patient it resolved for the ticket. Legacy rows linked by blind-index backfill only on an exact-one match; NULL = unproven, never guessed.';
COMMENT ON COLUMN patient_consents.patient_id IS 'The patients.id whose consent this ledger row records (Fase 3 slice 3). Written with the booking; legacy rows linked by blind-index backfill only on an exact-one match; NULL = unproven, never guessed.';
