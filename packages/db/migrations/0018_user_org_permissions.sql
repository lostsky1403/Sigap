-- 0018_user_org_permissions.sql
-- Codify the user/role-management and organization-management permission
-- keys as a migration, and grant all four to super_admin only.
--
-- WHY (found 2 Dec 2026, P-11): the organization directory 403'd for
-- EVERYONE in production, including super_admin. Migration 0017 carries
-- only 12 permission keys (queue x3, facility x2, audit, appointment x2,
-- schedule x2, notification x2) — organization.read / organization.manage
-- exist only in packages/db/seed/regional_tenancy.sql, which is dev-only
-- and was never run in production. Verified in prod: `permissions` = 12
-- rows, `role_permissions` with key LIKE 'organization%' = 0. The RBAC
-- resolver (apps/api/internal/auth/rbac_resolver.go) joins to the
-- permissions table, so a key with no row can never be granted, and the
-- route-level organization.read check fails closed for every actor.
-- user.read / user.manage are new keys for the same reason: the admin
-- user/role endpoints (P-11) need keys that exist in every environment
-- that runs migrations, not only in a dev seed.
--
-- GRANT SCOPE: super_admin only. The regional seed gives organization.*
-- to organization_admin (org-scoped) and organization.read to
-- regional_admin (read only); facility_admin / operator / viewer get
-- neither in the regional design. In production, where the regional
-- roles do not exist, only super_admin can hold these keys — so only
-- super_admin is granted them here. Regional roles keep exactly the
-- grants regional_tenancy.sql gives them; this migration does not touch
-- them, and it does not touch migration 0017 or regional_tenancy.sql.
--
-- Self-contained and idempotent: all inserts use ON CONFLICT DO NOTHING.
-- On a database where the regional seed was already applied (dev), the
-- permission rows already exist and only the four super_admin grants are
-- new. Forward-only: inserts only, touches no existing row or column.

-- Permission keys (same descriptions as seed/regional_tenancy.sql for the
-- organization pair; new descriptions for the user pair).
INSERT INTO permissions (key, description) VALUES
  ('organization.read', 'Read organization directory and non-sensitive operational overview'),
  ('organization.manage', 'Create/update organizations and their facility membership'),
  ('user.read', 'View application users and their global role assignments'),
  ('user.manage', 'Assign and revoke global roles for application users')
ON CONFLICT (key) DO NOTHING;

-- Grants: all four keys to super_admin only (see WHY above).
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM (VALUES
  ('super_admin', 'organization.read'),
  ('super_admin', 'organization.manage'),
  ('super_admin', 'user.read'),
  ('super_admin', 'user.manage')
) AS g(role_name, perm_key)
JOIN roles r ON r.name = g.role_name
JOIN permissions p ON p.key = g.perm_key
ON CONFLICT (role_id, permission_id) DO NOTHING;
