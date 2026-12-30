-- 0028_satusehat_sync.sql
-- Fase 4 wiring: SATUSEHAT sandbox client (PR #147, unwired) gains its
-- caller behind SIGAP_SATUSEHAT_ENABLED (default off; docs/operations/
-- satusehat-sandbox.md). The sandbox flow was proven end to end from the
-- operator laptop on 2026-12-30; production stays untouched because the
-- flag ships off and no facility is configured by this migration.
--
-- WHY: external_identifiers (0027) was created empty ahead of onboarding
-- with no write path. This slice is that write path, plus the Encounter
-- sync outbox:
--
--   1. Permission keys. Recording a NIK/IHS is the most sensitive write
--      in the system, so patient.identifier.manage mirrors
--      practitioner.manage / schedule.manage (0019): super_admin and
--      facility_admin only, never operator/viewer. satusehat.sync.read
--      (the per-visit sync status list) gets the same two roles: the
--      rows name patients and facilities, so it is not a viewer surface.
--      The RBAC resolver joins to permissions, so keys without rows can
--      never be granted (the 0018/0019 lesson); codifying them here is
--      what makes the routes grantable at all.
--
--   2. satusehat_encounter_sync, the outbox. One row per completed
--      visit (queue ticket in_service -> completed, or appointment
--      queued -> completed; the appointment resolves to its ticket so
--      both completion points converge on one row). The row is written
--      ONLY when the flag is on: flag off means zero behaviour change,
--      no row, no worker, routes answer 503. When the flag is on but a
--      precondition is missing (facility not configured, patient has no
--      NIK/IHS recorded) the row still lands, status='skipped' with a
--      machine-readable skip_reason, so the admin status list shows the
--      visit was considered and why it did not sync — never silence.
--
--      status lifecycle: pending -> sent (Encounter finished on
--      SATUSEHAT) | awaiting_diagnosis (Encounter created 'arrived',
--      no diagnosis data exists in SIGAP yet, so finishing it would
--      require fabricating a Condition — the sandbox proved 'finished'
--      requires a stored Condition; the row waits honestly) |
--      failed (dead-letter after bounded retries, or a non-retryable
--      answer such as patient-not-found / ambiguous MPI match) |
--      skipped (precondition missing at enqueue, see above).
--
--      No identifier value is ever stored here: patient_id points at
--      the sealed external_identifiers rows, and last_error_code is a
--      sanitized code (http_500, transport, patient_not_found, ...),
--      never a response body, which can echo a NIK.
--
--      encounter_id / condition_id are the SATUSEHAT resource ids once
--      created, so a retry resumes (PUT the same Encounter) instead of
--      minting a duplicate resource.
--
-- Self-contained and idempotent, forward-only, like 0019/0027. The new
-- table starts empty; the old API keeps serving against the widened
-- schema during the deploy window (it never reads or writes it).

-- Permission keys.
INSERT INTO permissions (key, description) VALUES
  ('patient.identifier.manage', 'Record or replace a patient NIK / Nomor IHS (sealed external identifier)'),
  ('satusehat.sync.read', 'View SATUSEHAT Encounter sync status per visit')
ON CONFLICT (key) DO NOTHING;

-- Grants: super_admin and facility_admin only (see header).
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM (VALUES
  ('super_admin', 'patient.identifier.manage'),
  ('facility_admin', 'patient.identifier.manage'),
  ('super_admin', 'satusehat.sync.read'),
  ('facility_admin', 'satusehat.sync.read')
) AS g(role_name, perm_key)
JOIN roles r ON r.name = g.role_name
JOIN permissions p ON p.key = g.perm_key
ON CONFLICT (role_id, permission_id) DO NOTHING;

CREATE TABLE IF NOT EXISTS satusehat_encounter_sync (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  queue_ticket_id UUID NULL REFERENCES queue_tickets(id) ON DELETE RESTRICT,
  appointment_id UUID NULL REFERENCES appointments(id) ON DELETE RESTRICT,
  facility_id UUID NOT NULL REFERENCES facilities(id) ON DELETE RESTRICT,
  patient_id UUID NULL REFERENCES patients(id) ON DELETE RESTRICT,
  status TEXT NOT NULL DEFAULT 'pending'
    CHECK (status IN ('pending', 'sent', 'awaiting_diagnosis', 'failed', 'skipped')),
  skip_reason TEXT NULL
    CHECK (skip_reason IS NULL OR skip_reason IN (
      'facility_not_configured', 'patient_identifier_missing', 'patient_not_linked')),
  encounter_id TEXT NULL,
  condition_id TEXT NULL,
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at TIMESTAMPTZ NULL,
  last_error_code TEXT NULL,
  visit_started_at TIMESTAMPTZ NOT NULL,
  visit_ended_at TIMESTAMPTZ NULL,
  sent_at TIMESTAMPTZ NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  CHECK (queue_ticket_id IS NOT NULL OR appointment_id IS NOT NULL),
  CHECK ((status = 'skipped') = (skip_reason IS NOT NULL)),
  CHECK (visit_ended_at IS NULL OR visit_ended_at >= visit_started_at)
);

-- One sync row per visit, whichever completion point fired first.
CREATE UNIQUE INDEX IF NOT EXISTS uq_satusehat_sync_queue_ticket
  ON satusehat_encounter_sync (queue_ticket_id)
  WHERE queue_ticket_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_satusehat_sync_appointment
  ON satusehat_encounter_sync (appointment_id)
  WHERE appointment_id IS NOT NULL;
-- Worker claim scan: due pending rows only.
CREATE INDEX IF NOT EXISTS idx_satusehat_sync_due
  ON satusehat_encounter_sync (next_attempt_at)
  WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_satusehat_sync_facility_status
  ON satusehat_encounter_sync (facility_id, status, created_at DESC);

COMMENT ON TABLE satusehat_encounter_sync IS 'SATUSEHAT Encounter sync outbox (Fase 4 wiring, migration 0028). One row per completed visit, written only when SIGAP_SATUSEHAT_ENABLED is on. Holds no identifier value: NIK/IHS stay sealed in external_identifiers.';
COMMENT ON COLUMN satusehat_encounter_sync.status IS 'pending | sent (Encounter finished) | awaiting_diagnosis (Encounter arrived, no diagnosis data in SIGAP yet) | failed (dead-letter / non-retryable) | skipped (precondition missing, see skip_reason).';
COMMENT ON COLUMN satusehat_encounter_sync.skip_reason IS 'facility_not_configured | patient_identifier_missing | patient_not_linked. Set exactly when status=skipped.';
COMMENT ON COLUMN satusehat_encounter_sync.encounter_id IS 'SATUSEHAT Encounter resource id once created; retries PUT this id instead of minting a duplicate.';
COMMENT ON COLUMN satusehat_encounter_sync.last_error_code IS 'Sanitized error code only (http_500, transport, patient_not_found, ambiguous_patient, ...). Response bodies are never stored: they can echo a NIK.';
