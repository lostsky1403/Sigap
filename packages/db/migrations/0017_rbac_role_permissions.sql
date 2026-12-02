-- 0017_rbac_role_permissions.sql
-- Codify the RBAC role -> permission grants as a migration.
--
-- WHY: migration 0003 created the roles/permissions/role_permissions TABLES
-- but inserted zero rows. The only thing that ever populated them was
-- packages/db/seed/rbac.sql, which is labelled "Dev-only ... NEVER run in
-- production" — so a fresh production database had ZERO grants and every
-- admin API route returned 403 (found 2 Dec 2026: role_permissions was empty
-- in prod; fixed by running the seed by hand). This migration makes the
-- grants part of the schema chain, so any environment that runs migrations
-- gets a working admin panel.
--
-- Self-contained and idempotent: inserts the 4 system roles, the 12
-- permission keys, and the 36 grants (super_admin 12, facility_admin 11,
-- operator 8, viewer 5) — exactly the content of seed/rbac.sql — all with
-- ON CONFLICT DO NOTHING. On a database where the seed was already applied
-- (e.g. prod, 2 Dec 2026) this is a no-op: existing rows keep their UUIDs,
-- no duplicates, no errors. Regional roles/permissions
-- (organization.*, organization_admin, regional_admin) live in
-- seed/regional_tenancy.sql and are deliberately NOT included here.
-- Forward-only: inserts only, touches no existing row or column.

-- Roles (same names/descriptions as seed/rbac.sql).
INSERT INTO roles (name, description, is_system) VALUES
  ('super_admin', 'Full system access for platform administrators', true),
  ('facility_admin', 'Manage one specific healthcare facility''s settings and queues', true),
  ('operator', 'Generate and manage queue tickets at a facility', true),
  ('viewer', 'Read-only access to non-sensitive facility data', true)
ON CONFLICT (name) DO NOTHING;

-- Permissions (same keys/descriptions as seed/rbac.sql).
INSERT INTO permissions (key, description) VALUES
  ('queue.generate', 'Generate a new queue ticket for a citizen'),
  ('queue.read', 'Read queue ticket information'),
  ('queue.manage', 'Manage queue status and operator actions'),
  ('facility.read', 'Read facility public data'),
  ('facility.manage', 'Update facility settings and bed counts'),
  ('audit.read', 'Query audit event logs'),
  ('appointment.read', 'View appointments and their status'),
  ('appointment.manage', 'Create, update, and cancel appointments; perform digital check-in'),
  ('schedule.read', 'View practitioner schedules and availability'),
  ('schedule.manage', 'Create and update practitioner schedules'),
  ('notification.read', 'View the notification outbox, masked recipients, and delivery attempts'),
  ('notification.manage', 'Retry or cancel pending/failed notifications in the outbox')
ON CONFLICT (key) DO NOTHING;

-- Grants: 36 (role, permission) pairs, identical to seed/rbac.sql.
-- super_admin 12 (all), facility_admin 11, operator 8, viewer 5.
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM (VALUES
  ('super_admin', 'queue.generate'),
  ('super_admin', 'queue.read'),
  ('super_admin', 'queue.manage'),
  ('super_admin', 'facility.read'),
  ('super_admin', 'facility.manage'),
  ('super_admin', 'audit.read'),
  ('super_admin', 'appointment.read'),
  ('super_admin', 'appointment.manage'),
  ('super_admin', 'schedule.read'),
  ('super_admin', 'schedule.manage'),
  ('super_admin', 'notification.read'),
  ('super_admin', 'notification.manage'),
  ('facility_admin', 'queue.generate'),
  ('facility_admin', 'queue.read'),
  ('facility_admin', 'queue.manage'),
  ('facility_admin', 'facility.read'),
  ('facility_admin', 'facility.manage'),
  ('facility_admin', 'appointment.read'),
  ('facility_admin', 'appointment.manage'),
  ('facility_admin', 'schedule.read'),
  ('facility_admin', 'schedule.manage'),
  ('facility_admin', 'notification.read'),
  ('facility_admin', 'notification.manage'),
  ('operator', 'queue.generate'),
  ('operator', 'queue.read'),
  ('operator', 'queue.manage'),
  ('operator', 'facility.read'),
  ('operator', 'appointment.read'),
  ('operator', 'appointment.manage'),
  ('operator', 'schedule.read'),
  ('operator', 'notification.read'),
  ('viewer', 'queue.read'),
  ('viewer', 'facility.read'),
  ('viewer', 'appointment.read'),
  ('viewer', 'schedule.read'),
  ('viewer', 'notification.read')
) AS g(role_name, perm_key)
JOIN roles r ON r.name = g.role_name
JOIN permissions p ON p.key = g.perm_key
ON CONFLICT (role_id, permission_id) DO NOTHING;
