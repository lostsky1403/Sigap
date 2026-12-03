-- 0019_practitioner_permissions.sql
-- Codify the practitioner-catalog permission keys as a migration, and
-- grant them mirroring the schedule pair (P-12).
--
-- WHY (found in the P-12 audit, F-16): the practitioners TABLE exists
-- since migration 0005 and the schedule handlers already accept
-- practitioner_id, but there was no practitioner API, UI, or permission
-- key anywhere — so no admin endpoint could ever be gated on it. The
-- RBAC resolver (apps/api/internal/auth/rbac_resolver.go) joins to the
-- permissions table, so a key with no row can never be granted, and a
-- route-level practitioner.read check would fail closed for every actor
-- (the same shape of failure migration 0018 fixed for user/org keys).
--
-- GRANT SCOPE: mirrors schedule.read / schedule.manage exactly, because
-- the catalog exists to serve schedule linking (P-12): a practitioner
-- is only ever named in the admin UI as the person on a schedule.
--   practitioner.read   -> super_admin, facility_admin, operator, viewer
--                          (same four roles as schedule.read: an operator
--                          or viewer who can read a schedule must be able
--                          to read the name on it, or the schedule list
--                          would render "-" for a row the system knows).
--   practitioner.manage -> super_admin, facility_admin
--                          (same two roles as schedule.manage: operators
--                          can run queues and appointments but cannot
--                          create schedules, so they cannot edit the
--                          catalog those schedules link to either).
-- Regional roles keep exactly the grants regional_tenancy.sql gives them;
-- this migration does not touch them, and it does not touch migration
-- 0017 or 0018.
--
-- Self-contained and idempotent: all inserts use ON CONFLICT DO NOTHING.
-- Forward-only: inserts only, touches no existing row or column.

-- Permission keys.
INSERT INTO permissions (key, description) VALUES
  ('practitioner.read', 'View practitioners in the facility catalog'),
  ('practitioner.manage', 'Create and update practitioners in the facility catalog')
ON CONFLICT (key) DO NOTHING;

-- Grants: read to all four system roles, manage to super_admin and
-- facility_admin — the schedule.read / schedule.manage grant sets.
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM (VALUES
  ('super_admin', 'practitioner.read'),
  ('facility_admin', 'practitioner.read'),
  ('operator', 'practitioner.read'),
  ('viewer', 'practitioner.read'),
  ('super_admin', 'practitioner.manage'),
  ('facility_admin', 'practitioner.manage')
) AS g(role_name, perm_key)
JOIN roles r ON r.name = g.role_name
JOIN permissions p ON p.key = g.perm_key
ON CONFLICT (role_id, permission_id) DO NOTHING;
