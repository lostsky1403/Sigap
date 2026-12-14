package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// P-11: admin user/role management and organization create/update.
//
// Two gaps this file closes (audit ~/workspace/sigap-uiux-feature-audit.md
// §P2 P-11, findings F-21/F-22):
//
//   - user/role management did not exist at all: no /admin/users route and
//     no endpoint; roles could only be granted via seed SQL or cmd/bootstrap.
//   - organizations were fully read-only: permission organization.manage
//     was seeded but no endpoint required it.
//
// The permission keys these handlers require (user.read, user.manage,
// organization.read, organization.manage) are codified by migration 0018,
// granted to super_admin only in production. Before 0018 the organization
// keys existed only in the dev-only regional seed, so the organization
// directory 403'd for everyone in production, including super_admin — the
// RBAC resolver joins the permissions table, and a key with no row can
// never be granted.
//
// Out of scope by design (see the PR body): creating user accounts (users
// are born from Better Auth sign-up; the provisioning hook keys by subject
// and deliberately does not link by email) and creating new roles (only
// assignment among roles already in the DB).
//
// Disable/enable (offboarding petugas) lives at the bottom of this file.
// The enforcement points predate it: app_users.status is the single
// identity-status source — the Better Auth session-creation gate refuses
// a new login for a non-active row, and the RBAC resolver filters
// status = 'active' on every API request, so an already-issued JWT
// resolves to zero permissions (and no AppUserID) the moment the row
// flips. Permissions never come from token claims, so there is no
// token-side cache to wait out; the flip IS the revocation.

// --- Response types ---

// adminUserResponse is one row of the admin user directory. Roles are the
// user's GLOBAL active roles only; facility/org-scoped assignments are a
// different axis and are never shown or touched here.
type adminUserResponse struct {
	ID          string     `json:"id"`
	Email       *string    `json:"email,omitempty"`
	DisplayName *string    `json:"display_name,omitempty"`
	Status      string     `json:"status"`
	Roles       []string   `json:"roles"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	// DisabledAt is when the account was disabled (migration 0021);
	// absent while the account is active.
	DisabledAt *time.Time `json:"disabled_at,omitempty"`
}

// adminRoleResponse is one role the editor may assign. It is the roles
// table as it stands; there is no create-role endpoint in v1.
type adminRoleResponse struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	IsSystem    bool   `json:"is_system"`
}

// updateUserRolesRequest is the PATCH /admin/users/{id}/roles body. Roles
// is a pointer so a missing field (nil) is a 400 while an explicit empty
// array (revoke every global role) is allowed, subject to the guards.
type updateUserRolesRequest struct {
	Roles *[]string `json:"roles"`
}

// createOrganizationRequest is the POST /admin/organizations body.
type createOrganizationRequest struct {
	Name   string `json:"name"`
	Region string `json:"region"`
}

// updateOrganizationRequest is the PATCH /admin/organizations/{id} body.
// Pointer fields mean "untouched" when absent, mirroring
// UpdateFacilityRequest.
type updateOrganizationRequest struct {
	Name     *string `json:"name,omitempty"`
	Region   *string `json:"region,omitempty"`
	IsActive *bool   `json:"is_active,omitempty"`
}

// extractUserID parses the app-user UUID from paths like
// /api/v1/admin/users/{id} (and the /roles suffix below it).
func extractUserID(path string) string {
	prefix := "/api/v1/admin/users/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	remainder := strings.TrimPrefix(path, prefix)
	if i := strings.IndexByte(remainder, '/'); i >= 0 {
		remainder = remainder[:i]
	}
	remainder = strings.TrimSpace(remainder)
	if _, err := uuid.Parse(remainder); err != nil {
		return ""
	}
	return remainder
}

// parseListPagination reads ?limit= / ?offset= the way ListNotifications
// reads ?limit=: an absent or unparsable value keeps the default, a value
// outside the bounds is clamped, never rejected. Default 100, max 500.
func parseListPagination(r *http.Request) (limit, offset int) {
	limit = 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 500 {
		limit = 500
	}
	offset = 0
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	return limit, offset
}

// logUserAccess records an audit event for a user-directory endpoint
// access. ResourceType is "user" (unlike logAccess, whose resource is
// hard-coded to "facility") and the resource id is the target app user.
func (h *AdminHandler) logUserAccess(r *http.Request, actor identity.Actor, action, status, detail, userID string) {
	if h.audit == nil {
		return
	}
	md := audit.SanitizeMetadata(map[string]any{
		"status": status,
		"detail": detail,
	})
	if userID != "" {
		md["user_id"] = userID
	}
	h.audit.LogEvent(r.Context(), audit.Event{
		Action:       action,
		ResourceType: "user",
		ResourceID:   userID,
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		RequestID:    identity.RequestIDFromContext(r.Context()),
		Metadata:     md,
	})
}

// logUserStatusAccess records a disable/enable audit event. The action
// strings are literals here (not a variable threaded from the caller)
// so the audit-action-labels pin can see both emissions statically —
// a variable action is exactly how a new audit action ships without a
// dropdown option or a server label.
func (h *AdminHandler) logUserStatusAccess(r *http.Request, actor identity.Actor, disable bool, status, detail, userID string) {
	if disable {
		h.logUserAccess(r, actor, "user.disabled", status, detail, userID)
		return
	}
	h.logUserAccess(r, actor, "user.enabled", status, detail, userID)
}

// globalRolesQuery is the single definition of "a user's global roles":
// assignments with no facility and no organization scope, active and not
// soft-deleted. Anything scoped is a different axis and is never listed,
// granted, or revoked by this file.
const globalRolesQuery = `
	SELECT r.name
	FROM user_roles ur
	JOIN roles r ON r.id = ur.role_id
	WHERE ur.user_id = $1
	  AND ur.facility_id IS NULL
	  AND ur.organization_id IS NULL
	  AND ur.status = 'active'
	  AND ur.deleted_at IS NULL
	ORDER BY r.name`

// scanAdminUser reads one adminUserResponse row: the user columns plus the
// aggregated global role names. The roles expression is COALESCE'd to an
// empty array so a user with no roles serialises as [] rather than null.
const adminUserSelect = `
	SELECT u.id, u.email, u.display_name, u.status, u.created_at, u.disabled_at,
	       COALESCE(array_agg(r.name ORDER BY r.name) FILTER (WHERE r.name IS NOT NULL), '{}')
	FROM app_users u
	LEFT JOIN user_roles ur
	       ON ur.user_id = u.id
	      AND ur.facility_id IS NULL
	      AND ur.organization_id IS NULL
	      AND ur.status = 'active'
	      AND ur.deleted_at IS NULL
	LEFT JOIN roles r ON r.id = ur.role_id`

func scanAdminUserRow(row pgx.Row) (adminUserResponse, error) {
	var u adminUserResponse
	var roles []string
	if err := row.Scan(&u.ID, &u.Email, &u.DisplayName, &u.Status, &u.CreatedAt, &u.DisabledAt, &roles); err != nil {
		return u, err
	}
	if roles == nil {
		roles = []string{}
	}
	u.Roles = roles
	return u, nil
}

// ListRoles handles GET /api/v1/admin/roles.
//
// The user editor needs the assignable role set from the API, not from a
// hard-coded client list: a role the client invents is a role the server
// will 400, and a role the server adds stays invisible until the client
// is redeployed. There is no create-role endpoint in v1; this is a read
// of the roles table as it stands.
func (h *AdminHandler) ListRoles(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !actor.IsDev && !actor.HasPermission("user.read") {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": []adminRoleResponse{}})
		h.logUserAccess(r, actor, "role.list", "denied", "missing user.read", "")
		return
	}

	rows, err := h.pool.Query(ctx,
		`SELECT id, name, COALESCE(description, ''), is_system
		 FROM roles ORDER BY name`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil daftar peran.")
		h.logUserAccess(r, actor, "role.list", "error", err.Error(), "")
		return
	}
	defer rows.Close()

	results := []adminRoleResponse{}
	for rows.Next() {
		var role adminRoleResponse
		if err := rows.Scan(&role.ID, &role.Name, &role.Description, &role.IsSystem); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca daftar peran.")
			h.logUserAccess(r, actor, "role.list", "error", err.Error(), "")
			return
		}
		results = append(results, role)
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": results})
	h.logUserAccess(r, actor, "role.list", "ok", "count:"+itoa(len(results)), "")
}

// ListUsers handles GET /api/v1/admin/users.
//
// A caller without user.read gets an empty list (the route-level
// user.read check 403s first in production; this is the defence-in-depth
// answer for a direct handler call, mirroring ListOrganizations).
// Soft-deleted users are never listed. Pagination is ?limit= (default
// 100, max 500) and ?offset=; the envelope carries the total so the
// client can page without a second round-trip.
func (h *AdminHandler) ListUsers(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !actor.IsDev && !actor.HasPermission("user.read") {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": []adminUserResponse{}, "total": 0})
		h.logUserAccess(r, actor, "user.list", "denied", "missing user.read", "")
		return
	}

	limit, offset := parseListPagination(r)

	var total int
	if err := h.pool.QueryRow(ctx,
		`SELECT count(*) FROM app_users WHERE deleted_at IS NULL`).Scan(&total); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data pengguna.")
		h.logUserAccess(r, actor, "user.list", "error", err.Error(), "")
		return
	}

	rows, err := h.pool.Query(ctx,
		adminUserSelect+`
		 WHERE u.deleted_at IS NULL
		 GROUP BY u.id, u.email, u.display_name, u.status, u.created_at
		 ORDER BY u.email NULLS LAST, u.created_at
		 LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data pengguna.")
		h.logUserAccess(r, actor, "user.list", "error", err.Error(), "")
		return
	}
	defer rows.Close()

	results := []adminUserResponse{}
	for rows.Next() {
		u, err := scanAdminUserRow(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal membaca data pengguna.")
			h.logUserAccess(r, actor, "user.list", "error", err.Error(), "")
			return
		}
		results = append(results, u)
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": results, "total": total})
	h.logUserAccess(r, actor, "user.list", "ok", "count:"+itoa(len(results)), "")
}

// GetUser handles GET /api/v1/admin/users/{id}.
//
// A missing user, a soft-deleted user, and a caller without user.read all
// answer 404: user existence is not leaked to an unauthorized caller,
// mirroring GetOrganizationOverview.
func (h *AdminHandler) GetUser(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractUserID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID pengguna tidak valid.")
		h.logUserAccess(r, actor, "user.get", "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !actor.IsDev && !actor.HasPermission("user.read") {
		writeError(w, http.StatusNotFound, "Pengguna tidak ditemukan.")
		h.logUserAccess(r, actor, "user.get", "not_found", "missing user.read", id)
		return
	}

	u, err := scanAdminUserRow(h.pool.QueryRow(ctx,
		adminUserSelect+`
		 WHERE u.id = $1 AND u.deleted_at IS NULL
		 GROUP BY u.id, u.email, u.display_name, u.status, u.created_at`, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Pengguna tidak ditemukan.")
			h.logUserAccess(r, actor, "user.get", "not_found", id, id)
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data pengguna.")
		h.logUserAccess(r, actor, "user.get", "error", err.Error(), id)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": u})
	h.logUserAccess(r, actor, "user.get", "ok", id, id)
}

// UpdateUserRoles handles PATCH /api/v1/admin/users/{id}/roles.
//
// The body {roles: [role names]} REPLACES the target user's GLOBAL role
// assignments only (facility_id IS NULL AND organization_id IS NULL).
// Facility/org-scoped assignments are never touched: a desired role that
// is currently held only in a scoped assignment is a 409, because the
// (user_id, role_id) primary key means a global row for that role cannot
// be added without converting — i.e. destroying — the scoped row.
//
// Guards, all decided inside one transaction so a denied request changes
// nothing:
//   - unknown role name -> 400;
//   - target user disabled -> 409; target user soft-deleted or missing -> 404;
//   - revoking super_admin from yourself -> 409;
//   - revoking super_admin from the last active global super_admin -> 409.
//     An empty array (revoke every global role) is allowed unless a guard
//     above fires.
func (h *AdminHandler) UpdateUserRoles(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractUserID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID pengguna tidak valid.")
		h.logUserAccess(r, actor, "user.roles.update", "error", "missing id", "")
		return
	}

	var req updateUserRolesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logUserAccess(r, actor, "user.roles.update", "error", "invalid json", id)
		return
	}
	if req.Roles == nil {
		writeError(w, http.StatusBadRequest, "Daftar peran wajib diisi.")
		h.logUserAccess(r, actor, "user.roles.update", "error", "missing roles", id)
		return
	}

	// Normalise: trim, drop blanks (a blank is a 400, not a silent skip),
	// de-duplicate preserving order.
	desired := make([]string, 0, len(*req.Roles))
	seen := make(map[string]struct{}, len(*req.Roles))
	for _, name := range *req.Roles {
		name = strings.TrimSpace(name)
		if name == "" {
			writeError(w, http.StatusBadRequest, "Nama peran tidak boleh kosong.")
			h.logUserAccess(r, actor, "user.roles.update", "error", "blank role", id)
			return
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		desired = append(desired, name)
	}
	desiredSet := seen

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !actor.IsDev && !actor.HasPermission("user.manage") {
		writeError(w, http.StatusForbidden, "Akses ditolak: Anda tidak memiliki izin untuk tindakan ini.")
		h.logUserAccess(r, actor, "user.roles.update", "denied", "missing user.manage", id)
		return
	}

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengubah peran pengguna.")
		h.logUserAccess(r, actor, "user.roles.update", "error", err.Error(), id)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// fail ends the request from inside the transaction: it rolls the
	// transaction back BEFORE writing the response and logging. The
	// audit insert takes an FK share lock on the actor's app_users row,
	// which deadlocks against this transaction's FOR UPDATE lock on the
	// same row whenever the actor is also the target (self-revoke, or
	// any other denial on one's own account): the handler would wait
	// for the audit insert while the insert waits for the transaction,
	// until the client disconnects. Rolling back first releases the
	// row lock, so the audit insert proceeds. Callers still return
	// after fail; the deferred rollback is then a harmless no-op.
	fail := func(code int, msg, logStatus, detail string) {
		_ = tx.Rollback(ctx)
		writeError(w, code, msg)
		h.logUserAccess(r, actor, "user.roles.update", logStatus, detail, id)
	}

	// Lock the target row first: the guards below (last super_admin, self
	// revoke) must observe the same state the write then changes.
	var status string
	var deletedAt *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT status, deleted_at FROM app_users WHERE id = $1 FOR UPDATE`, id,
	).Scan(&status, &deletedAt); err != nil {
		if err == pgx.ErrNoRows {
			fail(http.StatusNotFound, "Pengguna tidak ditemukan.", "not_found", id)
			return
		}
		fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
		return
	}
	if deletedAt != nil {
		fail(http.StatusNotFound, "Pengguna tidak ditemukan.", "not_found", "deleted user")
		return
	}
	// Disabled users keep their roles as they were: role changes on an
	// account that cannot sign in would be invisible either way, so
	// re-enable first (DisableUser/EnableUser below), then edit roles.
	if status == "disabled" {
		fail(http.StatusConflict, "Pengguna dinonaktifkan; peran tidak dapat diubah.", "denied", "disabled user")
		return
	}

	currentRows, err := tx.Query(ctx, globalRolesQuery, id)
	if err != nil {
		fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
		return
	}
	current := []string{}
	for currentRows.Next() {
		var name string
		if err := currentRows.Scan(&name); err != nil {
			currentRows.Close()
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
		current = append(current, name)
	}
	currentRows.Close()
	if err := currentRows.Err(); err != nil {
		fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
		return
	}
	currentSet := make(map[string]struct{}, len(current))
	for _, name := range current {
		currentSet[name] = struct{}{}
	}

	// Every desired role must exist in the roles table. v1 assigns among
	// existing roles only; there is no create-role endpoint.
	if len(desired) > 0 {
		rows, err := tx.Query(ctx,
			`SELECT name FROM roles WHERE name = ANY($1)`, desired)
		if err != nil {
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
		known := make(map[string]struct{}, len(desired))
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
				return
			}
			known[name] = struct{}{}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
		for _, name := range desired {
			if _, ok := known[name]; !ok {
				fail(http.StatusBadRequest, fmt.Sprintf("Peran tidak dikenal: %s.", name), "error", "unknown role "+name)
				return
			}
		}
	}

	// A desired role held only in a scoped assignment cannot also be held
	// globally: the (user_id, role_id) primary key allows one row per
	// user+role, so inserting the global row would convert (destroy) the
	// scoped one. Refuse loudly instead of silently re-scoping.
	if len(desired) > 0 {
		var scoped []string
		scopedRows, err := tx.Query(ctx,
			`SELECT r.name
			 FROM user_roles ur
			 JOIN roles r ON r.id = ur.role_id
			 WHERE ur.user_id = $1
			   AND (ur.facility_id IS NOT NULL OR ur.organization_id IS NOT NULL)
			   AND ur.deleted_at IS NULL
			   AND r.name = ANY($2)`, id, desired)
		if err != nil {
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
		for scopedRows.Next() {
			var name string
			if err := scopedRows.Scan(&name); err != nil {
				scopedRows.Close()
				fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
				return
			}
			scoped = append(scoped, name)
		}
		scopedRows.Close()
		if err := scopedRows.Err(); err != nil {
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
		if len(scoped) > 0 {
			fail(http.StatusConflict,
				fmt.Sprintf("Peran %s sudah diberikan dalam lingkup fasilitas/organisasi; cabut dulu penugasan tersebut.", strings.Join(scoped, ", ")), "denied", "scoped role conflict: "+strings.Join(scoped, ","))
			return
		}
	}

	// Guards: losing super_admin is only dangerous when the target holds
	// it globally now and the desired set drops it.
	_, hasSuperNow := currentSet["super_admin"]
	_, wantsSuper := desiredSet["super_admin"]
	if hasSuperNow && !wantsSuper {
		if actor.AppUserID != "" && actor.AppUserID == id {
			fail(http.StatusConflict, "Anda tidak dapat mencabut peran super_admin dari diri sendiri.", "denied", "self super_admin revoke")
			return
		}
		var holders int
		if err := tx.QueryRow(ctx,
			`SELECT count(DISTINCT ur.user_id)
			 FROM user_roles ur
			 JOIN roles r ON r.id = ur.role_id
			 WHERE r.name = 'super_admin'
			   AND ur.facility_id IS NULL
			   AND ur.organization_id IS NULL
			   AND ur.status = 'active'
			   AND ur.deleted_at IS NULL`,
		).Scan(&holders); err != nil {
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
		if holders <= 1 {
			fail(http.StatusConflict, "Tidak dapat mencabut peran super_admin dari super_admin aktif terakhir.", "denied", "last super_admin revoke")
			return
		}
	}

	// Apply: soft-delete (inactive + deleted_at) the global rows being
	// revoked, upsert the rows being granted. The upsert re-activates a
	// previously revoked global row instead of inserting a duplicate —
	// the (user_id, role_id) primary key forbids a second row.
	for _, name := range current {
		if _, keep := desiredSet[name]; keep {
			continue
		}
		if _, err := tx.Exec(ctx,
			`UPDATE user_roles
			 SET status = 'inactive', deleted_at = NOW()
			 FROM roles r
			 WHERE user_roles.user_id = $1
			   AND user_roles.role_id = r.id
			   AND r.name = $2
			   AND user_roles.facility_id IS NULL
			   AND user_roles.organization_id IS NULL
			   AND user_roles.status = 'active'
			   AND user_roles.deleted_at IS NULL`, id, name); err != nil {
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
	}
	for _, name := range desired {
		if _, already := currentSet[name]; already {
			continue
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_roles (user_id, role_id, facility_id, organization_id, status, deleted_at)
			 SELECT $1, id, NULL, NULL, 'active', NULL FROM roles WHERE name = $2
			 ON CONFLICT (user_id, role_id) DO UPDATE
			   SET status = 'active', deleted_at = NULL,
			       facility_id = NULL, organization_id = NULL`, id, name); err != nil {
			fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
			return
		}
	}

	if err := tx.Commit(ctx); err != nil {
		fail(http.StatusInternalServerError, "Gagal mengubah peran pengguna.", "error", err.Error())
		return
	}

	// One audit event per changed role (not one per request): a later
	// review must be able to say exactly which grant appeared or
	// disappeared, and when. No event when nothing changed.
	for _, name := range current {
		if _, keep := desiredSet[name]; !keep {
			h.logUserAccess(r, actor, "user.role.revoked", "ok", "role:"+name, id)
		}
	}
	for _, name := range desired {
		if _, had := currentSet[name]; !had {
			h.logUserAccess(r, actor, "user.role.granted", "ok", "role:"+name, id)
		}
	}

	// Re-read the target for the response (outside the committed tx).
	u, err := scanAdminUserRow(h.pool.QueryRow(ctx,
		adminUserSelect+`
		 WHERE u.id = $1 AND u.deleted_at IS NULL
		 GROUP BY u.id, u.email, u.display_name, u.status, u.created_at`, id))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data pengguna.")
		h.logUserAccess(r, actor, "user.roles.update", "error", err.Error(), id)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": u})
}

// DisableUser handles PATCH /api/v1/admin/users/{id}/disable and
// EnableUser its reverse, PATCH /api/v1/admin/users/{id}/enable.
//
// Offboarding petugas: a staff member who leaves must lose access
// without their history (audit rows, appointments, role assignments)
// being touched, and without manual SQL — until now status could only
// be flipped in the database by hand. The flip is the whole mechanism,
// because both enforcement points already read app_users.status:
//   - a NEW login is refused by the Better Auth session-creation gate
//     (identity-status.ts: no session row, no JWT, generic credential
//     error — the refusal does not reveal the account is disabled);
//   - an ALREADY-ISSUED JWT keeps verifying as a signature, but the
//     RBAC resolver re-resolves permissions from the DB on every
//     request and filters status = 'active', so it resolves to zero
//     permissions and an empty AppUserID immediately. There is no
//     permission cache and no claim-carried grant to wait out.
//
// The one residue is the Better Auth session cookie itself: it stays
// presentable until it expires, so the web shell may still render —
// but every API call behind it is denied as above, and no new session
// can be minted. Deleting auth-schema session rows from the Go API
// would couple it to Better Auth's private schema (which Go-only
// deployments do not have); the API-side denial is the enforcement,
// the cookie is only a shell.
//
// Guards, decided inside one transaction so a denied request changes
// nothing:
//   - disabling your own account -> 409 (an admin who could do this
//     could lock themselves out mid-offboarding; another admin does it);
//   - disabling the last ACTIVE global super_admin -> 409, mirroring
//     the last-super_admin role-revoke guard. A disabled holder does
//     not count: they cannot sign in, so they are no safety margin.
//     Enable has no guards — it only ever restores access.
//   - missing or soft-deleted target -> 404 (existence is not leaked).
//
// Idempotent: disabling an already-disabled user (or enabling an
// already-active one) answers 200 with the state as it stands and
// writes NO audit transition row — the trail records flips, not
// repeats. Denials and errors are audited like everywhere else here.
// Roles are preserved across a disable, so enable restores exactly the
// access the account had; role changes while disabled stay refused by
// UpdateUserRoles.
func (h *AdminHandler) DisableUser(w http.ResponseWriter, r *http.Request) {
	h.setUserDisabled(w, r, true)
}

// EnableUser handles PATCH /api/v1/admin/users/{id}/enable. See
// DisableUser for the mechanism and guards.
func (h *AdminHandler) EnableUser(w http.ResponseWriter, r *http.Request) {
	h.setUserDisabled(w, r, false)
}

func (h *AdminHandler) setUserDisabled(w http.ResponseWriter, r *http.Request, disable bool) {
	actor := identity.ActorFromContext(r.Context())
	verb := "mengaktifkan kembali"
	if disable {
		verb = "menonaktifkan"
	}
	id := extractUserID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID pengguna tidak valid.")
		h.logUserStatusAccess(r, actor, disable, "error", "missing id", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !actor.IsDev && !actor.HasPermission("user.manage") {
		writeError(w, http.StatusForbidden, "Akses ditolak: Anda tidak memiliki izin untuk tindakan ini.")
		h.logUserStatusAccess(r, actor, disable, "denied", "missing user.manage", id)
		return
	}

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal "+verb+" pengguna.")
		h.logUserStatusAccess(r, actor, disable, "error", err.Error(), id)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// fail rolls back BEFORE responding/logging, for the same audit
	// deadlock reason documented in UpdateUserRoles (actor == target
	// is exactly the self-disable case).
	fail := func(code int, msg, logStatus, detail string) {
		_ = tx.Rollback(ctx)
		writeError(w, code, msg)
		h.logUserStatusAccess(r, actor, disable, logStatus, detail, id)
	}

	var status string
	var deletedAt *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT status, deleted_at FROM app_users WHERE id = $1 FOR UPDATE`, id,
	).Scan(&status, &deletedAt); err != nil {
		if err == pgx.ErrNoRows {
			fail(http.StatusNotFound, "Pengguna tidak ditemukan.", "not_found", id)
			return
		}
		fail(http.StatusInternalServerError, "Gagal "+verb+" pengguna.", "error", err.Error())
		return
	}
	if deletedAt != nil {
		fail(http.StatusNotFound, "Pengguna tidak ditemukan.", "not_found", "deleted user")
		return
	}

	// Already in the desired state: idempotent 200, no audit transition.
	if (disable && status == "disabled") || (!disable && status == "active") {
		_ = tx.Rollback(ctx)
		h.writeAdminUser(w, r, actor, disable, id)
		return
	}

	if disable {
		if actor.AppUserID != "" && actor.AppUserID == id {
			fail(http.StatusConflict, "Anda tidak dapat menonaktifkan akun Anda sendiri. Minta admin lain melakukannya.", "denied", "self disable")
			return
		}
		// Last active global super_admin: only dangerous when the target
		// holds the role globally now. Holders are counted among ACTIVE,
		// non-deleted users — a disabled super_admin cannot sign in and
		// is no safety margin.
		var holdsSuper bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM user_roles ur
			   JOIN roles r ON r.id = ur.role_id
			   WHERE ur.user_id = $1 AND r.name = 'super_admin'
			     AND ur.facility_id IS NULL AND ur.organization_id IS NULL
			     AND ur.status = 'active' AND ur.deleted_at IS NULL)`, id,
		).Scan(&holdsSuper); err != nil {
			fail(http.StatusInternalServerError, "Gagal "+verb+" pengguna.", "error", err.Error())
			return
		}
		if holdsSuper {
			var holders int
			if err := tx.QueryRow(ctx,
				`SELECT count(DISTINCT ur.user_id)
				 FROM user_roles ur
				 JOIN roles r ON r.id = ur.role_id
				 JOIN app_users u ON u.id = ur.user_id
				 WHERE r.name = 'super_admin'
				   AND ur.facility_id IS NULL
				   AND ur.organization_id IS NULL
				   AND ur.status = 'active'
				   AND ur.deleted_at IS NULL
				   AND u.status = 'active'
				   AND u.deleted_at IS NULL`,
			).Scan(&holders); err != nil {
				fail(http.StatusInternalServerError, "Gagal "+verb+" pengguna.", "error", err.Error())
				return
			}
			if holders <= 1 {
				fail(http.StatusConflict, "Tidak dapat menonaktifkan super_admin aktif terakhir. Berikan peran super_admin ke pengguna aktif lain dulu.", "denied", "last super_admin disable")
				return
			}
		}
	}

	if disable {
		_, err = tx.Exec(ctx,
			`UPDATE app_users SET status = 'disabled', disabled_at = NOW(), updated_at = NOW() WHERE id = $1`, id)
	} else {
		_, err = tx.Exec(ctx,
			`UPDATE app_users SET status = 'active', disabled_at = NULL, updated_at = NOW() WHERE id = $1`, id)
	}
	if err != nil {
		fail(http.StatusInternalServerError, "Gagal "+verb+" pengguna.", "error", err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(http.StatusInternalServerError, "Gagal "+verb+" pengguna.", "error", err.Error())
		return
	}

	h.logUserStatusAccess(r, actor, disable, "ok", id, id)
	h.writeAdminUser(w, r, actor, disable, id)
}

// writeAdminUser re-reads one user for a mutation response, the same
// shape GetUser returns. disable names the audit event for the error
// path only; the success path is logged by the caller (a transition
// row, or nothing for an idempotent repeat).
func (h *AdminHandler) writeAdminUser(w http.ResponseWriter, r *http.Request, actor identity.Actor, disable bool, id string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	u, err := scanAdminUserRow(h.pool.QueryRow(ctx,
		adminUserSelect+`
		 WHERE u.id = $1 AND u.deleted_at IS NULL
		 GROUP BY u.id, u.email, u.display_name, u.status, u.created_at`, id))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil data pengguna.")
		h.logUserStatusAccess(r, actor, disable, "error", err.Error(), id)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": u})
}

// CreateOrganization handles POST /api/v1/admin/organizations.
//
// Creating an organization is a global act: it is outside every existing
// org scope, so an org-scoped organization.manage (the regional seed's
// organization_admin) cannot do it — only an actor with unrestricted org
// scope (a global super_admin, or dev) may. In production only
// super_admin holds organization.manage at all (migration 0018), so the
// scope check and the permission check agree there; the scope check is
// what keeps the regional dev shape from becoming an escalation.
func (h *AdminHandler) CreateOrganization(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	var req createOrganizationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logOrgAccess(r, actor, "organization.created", "error", "invalid json", "")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "Nama organisasi wajib diisi.")
		h.logOrgAccess(r, actor, "organization.created", "validation_error", "empty name", "")
		return
	}
	if strings.TrimSpace(req.Region) == "" {
		writeError(w, http.StatusBadRequest, "Wilayah organisasi wajib diisi.")
		h.logOrgAccess(r, actor, "organization.created", "validation_error", "empty region", "")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !actor.IsDev && !actor.HasPermission("organization.manage") {
		writeError(w, http.StatusForbidden, "Akses ditolak: Anda tidak memiliki izin untuk tindakan ini.")
		h.logOrgAccess(r, actor, "organization.created", "denied", "missing organization.manage", "")
		return
	}
	scope := auth.OrganizationScopeForActor(ctx, actor, h.orgScope)
	if scope.Err != nil || !scope.Unrestricted {
		detail := "organization creation requires unrestricted scope"
		if scope.Err != nil {
			detail = "scope resolution failed"
		}
		writeError(w, http.StatusForbidden, "Pembuatan organisasi memerlukan akses global.")
		h.logOrgAccess(r, actor, "organization.created", "denied", detail, "")
		return
	}

	var o organizationResponse
	err := h.pool.QueryRow(ctx,
		`INSERT INTO organizations (name, region, is_active)
		 VALUES ($1, $2, true)
		 RETURNING id, name, region, is_active, created_at, updated_at`,
		strings.TrimSpace(req.Name), strings.TrimSpace(req.Region),
	).Scan(&o.ID, &o.Name, &o.Region, &o.IsActive, &o.CreatedAt, &o.UpdatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			writeError(w, http.StatusConflict, "Organisasi dengan nama tersebut sudah ada.")
			h.logOrgAccess(r, actor, "organization.created", "error", "duplicate name", "")
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal membuat organisasi.")
		h.logOrgAccess(r, actor, "organization.created", "error", err.Error(), "")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "data": o})
	h.logOrgAccess(r, actor, "organization.created", "ok", o.ID, o.ID)
}

// UpdateOrganization handles PATCH /api/v1/admin/organizations/{id}.
//
// The target must be inside the actor's org scope (404 otherwise, so org
// existence is never leaked across scopes — the same rule as
// GetOrganizationOverview). A duplicate name is a 409. There is no DELETE:
// facilities reference organizations ON DELETE RESTRICT, and the repo has
// a no-DELETE pattern for admin-managed entities.
func (h *AdminHandler) UpdateOrganization(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())
	id := extractOrganizationID(r.URL.Path)
	if id == "" {
		writeError(w, http.StatusBadRequest, "ID organisasi tidak valid.")
		h.logOrgAccess(r, actor, "organization.updated", "error", "missing id", "")
		return
	}

	var req updateOrganizationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Format permintaan tidak valid.")
		h.logOrgAccess(r, actor, "organization.updated", "error", "invalid json", id)
		return
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		writeError(w, http.StatusBadRequest, "Nama organisasi tidak boleh kosong.")
		h.logOrgAccess(r, actor, "organization.updated", "validation_error", "empty name", id)
		return
	}
	if req.Region != nil && strings.TrimSpace(*req.Region) == "" {
		writeError(w, http.StatusBadRequest, "Wilayah organisasi tidak boleh kosong.")
		h.logOrgAccess(r, actor, "organization.updated", "validation_error", "empty region", id)
		return
	}

	// Build dynamic SET clauses so nil fields are untouched, mirroring
	// UpdateFacility.
	var setClauses []string
	var args []any
	argIdx := 1
	if req.Name != nil {
		setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
		args = append(args, strings.TrimSpace(*req.Name))
		argIdx++
	}
	if req.Region != nil {
		setClauses = append(setClauses, fmt.Sprintf("region = $%d", argIdx))
		args = append(args, strings.TrimSpace(*req.Region))
		argIdx++
	}
	if req.IsActive != nil {
		setClauses = append(setClauses, fmt.Sprintf("is_active = $%d", argIdx))
		args = append(args, *req.IsActive)
		argIdx++
	}
	if len(setClauses) == 0 {
		writeError(w, http.StatusBadRequest, "Tidak ada data yang diubah.")
		h.logOrgAccess(r, actor, "organization.updated", "error", "no fields", id)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !actor.IsDev && !actor.HasPermission("organization.manage") {
		writeError(w, http.StatusForbidden, "Akses ditolak: Anda tidak memiliki izin untuk tindakan ini.")
		h.logOrgAccess(r, actor, "organization.updated", "denied", "missing organization.manage", id)
		return
	}

	target, err := uuid.Parse(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, "ID organisasi tidak valid.")
		h.logOrgAccess(r, actor, "organization.updated", "error", "invalid id", id)
		return
	}
	orgScope := auth.OrganizationScopeForActor(ctx, actor, h.orgScope)
	if !actor.IsDev && !auth.OrganizationScopeResultAllows(orgScope, target) {
		writeError(w, http.StatusNotFound, "Organisasi tidak ditemukan.")
		h.logOrgAccess(r, actor, "organization.updated", "not_found", "organization out of scope", id)
		return
	}

	setClauses = append(setClauses, "updated_at = NOW()")
	query := fmt.Sprintf("UPDATE organizations SET %s WHERE id = $%d RETURNING id, name, region, is_active, created_at, updated_at",
		strings.Join(setClauses, ", "), argIdx)
	args = append(args, id)

	var o organizationResponse
	err = h.pool.QueryRow(ctx, query, args...).Scan(
		&o.ID, &o.Name, &o.Region, &o.IsActive, &o.CreatedAt, &o.UpdatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "Organisasi tidak ditemukan.")
			h.logOrgAccess(r, actor, "organization.updated", "not_found", id, id)
			return
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			writeError(w, http.StatusConflict, "Organisasi dengan nama tersebut sudah ada.")
			h.logOrgAccess(r, actor, "organization.updated", "error", "duplicate name", id)
			return
		}
		writeError(w, http.StatusInternalServerError, "Gagal memperbarui organisasi.")
		h.logOrgAccess(r, actor, "organization.updated", "error", err.Error(), id)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": o})
	h.logOrgAccess(r, actor, "organization.updated", "ok", o.ID, o.ID)
}

// UsersRouter dispatches admin user requests by method and path suffix,
// mirroring OrganizationsRouter. One dispatcher for both the bare and the
// prefixed path, which is the arrangement that cannot shadow (see
// registerAdminRoutes).
func (h *AdminHandler) UsersRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Path == "/api/v1/admin/users" {
			h.ListUsers(w, r)
			return
		}
		h.GetUser(w, r)
	case http.MethodPatch:
		if strings.HasSuffix(r.URL.Path, "/roles") {
			h.UpdateUserRoles(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/disable") {
			h.DisableUser(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/enable") {
			h.EnableUser(w, r)
			return
		}
		writeError(w, http.StatusMethodNotAllowed, "Metode tidak diizinkan.")
	default:
		writeError(w, http.StatusMethodNotAllowed, "Metode tidak diizinkan.")
	}
}

// RolesRouter dispatches the read-only role directory.
func (h *AdminHandler) RolesRouter(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.ListRoles(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "Metode tidak diizinkan.")
	}
}
