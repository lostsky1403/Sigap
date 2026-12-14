-- 0021_user_disabled_at.sql
-- Offboarding petugas: record WHEN an account was disabled.
--
-- app_users.status ('active' | 'disabled', migration 0003) is already the
-- single authoritative identity-status source: the Better Auth
-- session-creation gate refuses a new login for a non-active row, and the
-- Go RBAC resolver filters status = 'active' on every request, so an
-- already-issued JWT resolves to zero permissions the moment the row
-- flips. What was missing is any supported way to flip it (no endpoint,
-- no UI — manual SQL only) and any record of when it happened.
--
-- disabled_at is that record. It is maintained by the admin
-- disable/enable endpoints alongside status (set on disable, cleared on
-- enable). There is deliberately no CHECK tying the two columns: older
-- fixtures and operator SQL flip status alone, and a constraint would
-- turn those writes into failures without making the status itself any
-- more trustworthy — status remains the enforcement column, disabled_at
-- is evidence. Existing disabled rows are backfilled from updated_at,
-- the closest honest timestamp available.
--
-- Historical data is untouched: audit events, appointments and role
-- assignments keep referencing the user exactly as before; disabling is
-- a status flip, never a delete.

ALTER TABLE app_users
  ADD COLUMN IF NOT EXISTS disabled_at TIMESTAMPTZ;

UPDATE app_users
   SET disabled_at = updated_at
 WHERE status = 'disabled'
   AND disabled_at IS NULL;

COMMENT ON COLUMN app_users.disabled_at IS 'When the account was disabled by an admin (offboarding). NULL while active. Maintained with status by the admin disable/enable endpoints; status is the enforcement column.';
