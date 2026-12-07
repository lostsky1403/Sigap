-- 0020_patient_consents.sql
-- Consent ledger for booking (P-18, finding #4 L5.1).
--
-- WHY: until this migration, consent existed only as a pure-Go evaluator
-- (apps/api/internal/consent/policy.go) with ZERO callers and no storage
-- behind it — the audit called it "consent 0 caller" (F-29). Booking stored
-- a citizen's name + phone and enqueued confirmation notifications without
-- ever recording that the citizen agreed to either. This table is the
-- ledger the evaluator's design always assumed: one row per appointment
-- recording that the booker explicitly consented, which text version they
-- saw, and when (if ever) they withdrew it.
--
-- SCOPE (deliberate, see design/patient-identity-consent.md §6):
--   - purpose is a single value, 'appointment': processing the booking
--     itself plus sending reminders about it. Withdrawing it stops FUTURE
--     notification sends for that appointment (the Enqueue gate reads this
--     table); it does not delete the appointment or undo processing that
--     already happened — that is a data-subject-rights flow (finding #4
--     L6), not a withdrawal.
--   - patient_phone is stored in the canonical +62 form (P-17), the same
--     posture as appointments.patient_phone. No NIK, no identity mapping.
--   - withdrawal is an UPDATE (withdrawn_at), never a DELETE: the ledger
--     is append-only in spirit — a withdrawn grant must stay readable so
--     an auditor can see it was granted and then withdrawn.
--   - walk-in / counter tickets create NO consent row: the counter flow
--     is operator-mediated with the patient physically present, and it
--     enqueues no notification, so there is no send to gate. Recorded as
--     an explicit boundary in the P-18 PR body, not a silent gap.
--
-- SAFE on existing data: forward-only, creates one new table, touches no
-- existing row or column. Appointments booked before P-18 have no ledger
-- row; the Enqueue gate treats a missing row as grandfathered (allow),
-- and only a present-but-withdrawn row refuses a send.
-- Self-contained and idempotent: CREATE TABLE IF NOT EXISTS + IF NOT
-- EXISTS indexes, so a re-run is a no-op.

CREATE TABLE IF NOT EXISTS patient_consents (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  appointment_id UUID NOT NULL REFERENCES appointments(id) ON DELETE CASCADE,
  patient_phone TEXT NOT NULL,
  purpose TEXT NOT NULL DEFAULT 'appointment' CHECK (purpose IN ('appointment')),
  text_version TEXT NOT NULL DEFAULT 'v1',
  granted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  withdrawn_at TIMESTAMPTZ NULL,
  withdrawn_via TEXT NULL CHECK (withdrawn_via IS NULL OR withdrawn_via IN ('citizen', 'admin')),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (appointment_id, purpose)
);

CREATE INDEX IF NOT EXISTS idx_patient_consents_appointment_id ON patient_consents (appointment_id);
CREATE INDEX IF NOT EXISTS idx_patient_consents_patient_phone ON patient_consents (patient_phone);

COMMENT ON TABLE patient_consents IS 'Booking consent ledger (P-18 / finding #4 L5.1). One row per appointment: explicit consent to process the booking and send reminders about it, with withdrawal recorded in place. Never store NIK or any identity mapping here.';
COMMENT ON COLUMN patient_consents.patient_phone IS 'Canonical +62 phone (P-17), same posture as appointments.patient_phone.';
COMMENT ON COLUMN patient_consents.withdrawn_at IS 'NULL while consent is active; set by the citizen withdrawal endpoint (or an admin action). A withdrawn row refuses future notification sends via the Enqueue gate.';
