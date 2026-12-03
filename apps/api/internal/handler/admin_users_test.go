package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/router"
)

// ---------------------------------------------------------------------------
// P-11: admin user/role management + organization create/update.
// DB-backed, via the same throwaway test_scope schema as the facility scope
// suite (newScopeTestPool applies the full 0001..0018 chain).
// ---------------------------------------------------------------------------

func p11Handler(pool *pgxpool.Pool, withAudit bool) *AdminHandler {
	h := NewAdminHandler(pool)
	if withAudit {
		h = h.WithAudit(audit.NewService(pool))
	}
	// NewDBFacilityScope is a DBFacilityScopeMarker, so this also wires the
	// DB-backed organization scope resolver used by the org handlers.
	return h.WithFacilityScopeResolver(auth.NewDBFacilityScope(pool))
}

// dispatchP11 routes a request to the P-11 routers the way the mux does:
// users, roles, organizations. The actor is attached to the context
// directly, bypassing the middleware chain (the chain itself is covered
// by TestAdminUsers_MiddlewareMatrix below).
func dispatchP11(h *AdminHandler, method, path, body string, actor identity.Actor) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if body != "" {
		req.Body = nopCloser{Reader: stringReader(body)}
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	switch {
	case strings.HasPrefix(path, "/api/v1/admin/users"):
		h.UsersRouter(rec, req)
	case strings.HasPrefix(path, "/api/v1/admin/roles"):
		h.RolesRouter(rec, req)
	case strings.HasPrefix(path, "/api/v1/admin/organizations"):
		h.OrganizationsRouter(rec, req)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec
}

func p11SeedUser(t *testing.T, pool *pgxpool.Pool, subject string) string {
	t.Helper()
	id := uuid.NewString()
	if err := seedAppUser(context.Background(), pool, id, subject); err != nil {
		t.Fatalf("seed user %s: %v", subject, err)
	}
	return id
}

// p11GlobalRole grants an existing app user a named role globally
// (facility_id AND organization_id NULL).
func p11GlobalRole(t *testing.T, pool *pgxpool.Pool, appUserID, roleName string) {
	t.Helper()
	seedNamedRoleAtFacility(t, pool, appUserID, roleName, "")
}

// p11SuperAdmin seeds a user as a global super_admin (DB row) and returns
// the actor resolved through the real RBAC resolver, so the flat key set
// comes from the migration 0017+0018 grants, not from a hand-built list.
func p11SuperAdmin(t *testing.T, pool *pgxpool.Pool, subject string) (string, identity.Actor) {
	t.Helper()
	id := p11SeedUser(t, pool, subject)
	if err := seedGlobalSuperAdminRole(context.Background(), pool, id); err != nil {
		t.Fatalf("seed super_admin %s: %v", subject, err)
	}
	return id, dbScopedActor(t, pool, id)
}

func decodeP11User(t *testing.T, body []byte) adminUserResponse {
	t.Helper()
	var resp struct {
		Data adminUserResponse `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode user: %v: %s", err, body)
	}
	return resp.Data
}

func decodeP11Users(t *testing.T, body []byte) ([]adminUserResponse, int) {
	t.Helper()
	var resp struct {
		Data  []adminUserResponse `json:"data"`
		Total int                 `json:"total"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode users: %v: %s", err, body)
	}
	return resp.Data, resp.Total
}

func p11GlobalRoles(t *testing.T, pool *pgxpool.Pool, appUserID string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), globalRolesQuery, appUserID)
	if err != nil {
		t.Fatalf("query global roles: %v", err)
	}
	defer rows.Close()
	roles := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan role: %v", err)
		}
		roles = append(roles, name)
	}
	return roles
}

func p11ScopedRoles(t *testing.T, pool *pgxpool.Pool, appUserID string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT r.name FROM user_roles ur JOIN roles r ON r.id = ur.role_id
		  WHERE ur.user_id = $1
		    AND (ur.facility_id IS NOT NULL OR ur.organization_id IS NOT NULL)
		    AND ur.status = 'active' AND ur.deleted_at IS NULL
		  ORDER BY r.name`, appUserID)
	if err != nil {
		t.Fatalf("query scoped roles: %v", err)
	}
	defer rows.Close()
	roles := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan role: %v", err)
		}
		roles = append(roles, name)
	}
	return roles
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAdminUsers_ListUsers(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	adminID, admin := p11SuperAdmin(t, pool, "p11-admin-list")
	userA := p11SeedUser(t, pool, "p11-alice")
	p11GlobalRole(t, pool, userA, "viewer")
	userB := p11SeedUser(t, pool, "p11-budi")
	p11GlobalRole(t, pool, userB, "operator")
	// The admin itself is a third listed user.
	_ = adminID

	h := p11Handler(pool, false)
	rec := dispatchP11(h, http.MethodGet, "/api/v1/admin/users", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d: %s", rec.Code, rec.Body.String())
	}
	users, total := decodeP11Users(t, rec.Body.Bytes())
	if total != 3 {
		t.Fatalf("total=%d want 3", total)
	}
	if len(users) != 3 {
		t.Fatalf("len=%d want 3", len(users))
	}
	byID := map[string]adminUserResponse{}
	for _, u := range users {
		byID[u.ID] = u
	}
	if !equalStrings(byID[userA].Roles, []string{"viewer"}) {
		t.Fatalf("alice roles=%v want [viewer]", byID[userA].Roles)
	}
	if !equalStrings(byID[userB].Roles, []string{"operator"}) {
		t.Fatalf("budi roles=%v want [operator]", byID[userB].Roles)
	}
	if !equalStrings(byID[adminID].Roles, []string{"super_admin"}) {
		t.Fatalf("admin roles=%v want [super_admin]", byID[adminID].Roles)
	}

	// Pagination: limit=1 returns one row but the same total; offset=1
	// returns a different first row.
	rec = dispatchP11(h, http.MethodGet, "/api/v1/admin/users?limit=1", "", admin)
	users, total = decodeP11Users(t, rec.Body.Bytes())
	if total != 3 || len(users) != 1 {
		t.Fatalf("limit=1: total=%d len=%d want 3/1", total, len(users))
	}
	first := users[0].ID
	rec = dispatchP11(h, http.MethodGet, "/api/v1/admin/users?limit=1&offset=1", "", admin)
	users, _ = decodeP11Users(t, rec.Body.Bytes())
	if len(users) != 1 || users[0].ID == first {
		t.Fatalf("offset=1 did not page: first=%s second=%v", first, users)
	}

	// A caller without user.read gets an empty list, not an error: the
	// route-level check 403s first in production; this is the
	// defence-in-depth answer for a direct handler call.
	plain := makeScopedActor(p11SeedUser(t, pool, "p11-plain"), "queue.read")
	rec = dispatchP11(h, http.MethodGet, "/api/v1/admin/users", "", plain)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-permission list status=%d want 200", rec.Code)
	}
	users, total = decodeP11Users(t, rec.Body.Bytes())
	if total != 0 || len(users) != 0 {
		t.Fatalf("no-permission list: total=%d len=%d want 0/0", total, len(users))
	}
	_ = ctx
}

func TestAdminUsers_GetUserAndRoles(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()

	_, admin := p11SuperAdmin(t, pool, "p11-admin-get")
	userA := p11SeedUser(t, pool, "p11-alice-get")
	p11GlobalRole(t, pool, userA, "viewer")

	h := p11Handler(pool, false)

	rec := dispatchP11(h, http.MethodGet, "/api/v1/admin/users/"+userA, "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d: %s", rec.Code, rec.Body.String())
	}
	u := decodeP11User(t, rec.Body.Bytes())
	if u.ID != userA || !equalStrings(u.Roles, []string{"viewer"}) {
		t.Fatalf("get user=%+v want id=%s roles=[viewer]", u, userA)
	}

	// Unknown id -> 404; caller without user.read -> 404 (no leak).
	rec = dispatchP11(h, http.MethodGet, "/api/v1/admin/users/"+uuid.NewString(), "", admin)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown user status=%d want 404", rec.Code)
	}
	plain := makeScopedActor(p11SeedUser(t, pool, "p11-plain-get"), "queue.read")
	rec = dispatchP11(h, http.MethodGet, "/api/v1/admin/users/"+userA, "", plain)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no-permission get status=%d want 404", rec.Code)
	}

	// Roles directory: the four system roles from the migration chain.
	rec = dispatchP11(h, http.MethodGet, "/api/v1/admin/roles", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("roles status=%d: %s", rec.Code, rec.Body.String())
	}
	var rolesResp struct {
		Data []adminRoleResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rolesResp); err != nil {
		t.Fatalf("decode roles: %v", err)
	}
	names := []string{}
	for _, r := range rolesResp.Data {
		names = append(names, r.Name)
	}
	if !equalStrings(names, []string{"facility_admin", "operator", "super_admin", "viewer"}) {
		t.Fatalf("roles=%v want the four system roles", names)
	}
}

func TestAdminUsers_UpdateRoles_HappyPathAndScopedUntouched(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	_, admin := p11SuperAdmin(t, pool, "p11-admin-patch")
	target := p11SeedUser(t, pool, "p11-target")
	p11GlobalRole(t, pool, target, "viewer")

	// A facility-scoped operator grant must survive a global replace.
	fac := uuid.NewString()
	seedFacilityByName(ctx, pool, fac, "P11 Facility")
	seedNamedRoleAtFacility(t, pool, target, "operator", fac)
	if got := p11ScopedRoles(t, pool, target); !equalStrings(got, []string{"operator"}) {
		t.Fatalf("scoped setup roles=%v want [operator]", got)
	}

	h := p11Handler(pool, true)
	rec := dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/roles",
		`{"roles":["operator","viewer"]}`, admin)
	// operator is held scoped, so asking for it globally is a 409, not a
	// silent re-scope: prove the guard first, then the happy path.
	if rec.Code != http.StatusConflict {
		t.Fatalf("scoped conflict status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if got := p11ScopedRoles(t, pool, target); !equalStrings(got, []string{"operator"}) {
		t.Fatalf("scoped roles after denied patch=%v want [operator]", got)
	}

	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/roles",
		`{"roles":["viewer","facility_admin"]}`, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status=%d: %s", rec.Code, rec.Body.String())
	}
	u := decodeP11User(t, rec.Body.Bytes())
	if !equalStrings(u.Roles, []string{"facility_admin", "viewer"}) {
		t.Fatalf("patched roles=%v want [facility_admin viewer]", u.Roles)
	}
	if got := p11GlobalRoles(t, pool, target); !equalStrings(got, []string{"facility_admin", "viewer"}) {
		t.Fatalf("db global roles=%v want [facility_admin viewer]", got)
	}
	if got := p11ScopedRoles(t, pool, target); !equalStrings(got, []string{"operator"}) {
		t.Fatalf("scoped roles after patch=%v want [operator] untouched", got)
	}

	// Audit: exactly one grant event for the added role.
	var auditCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events
		  WHERE action = 'user.role.granted' AND resource_id = $1`, target).Scan(&auditCount); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("granted audit events=%d want 1", auditCount)
	}

	// Empty array revokes every global role; the scoped grant still stands.
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/roles",
		`{"roles":[]}`, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke-all status=%d: %s", rec.Code, rec.Body.String())
	}
	u = decodeP11User(t, rec.Body.Bytes())
	if len(u.Roles) != 0 {
		t.Fatalf("revoke-all roles=%v want []", u.Roles)
	}
	if got := p11ScopedRoles(t, pool, target); !equalStrings(got, []string{"operator"}) {
		t.Fatalf("scoped roles after revoke-all=%v want [operator]", got)
	}
}

func TestAdminUsers_UpdateRoles_Guards(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	adminID, admin := p11SuperAdmin(t, pool, "p11-admin-guards")

	h := p11Handler(pool, false)
	patch := func(target, body string, actor identity.Actor) *httptest.ResponseRecorder {
		return dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/roles", body, actor)
	}

	// Unknown role -> 400, nothing changes.
	target := p11SeedUser(t, pool, "p11-guard-target")
	p11GlobalRole(t, pool, target, "viewer")
	rec := patch(target, `{"roles":["viewer","no_such_role"]}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown role status=%d want 400", rec.Code)
	}
	if got := p11GlobalRoles(t, pool, target); !equalStrings(got, []string{"viewer"}) {
		t.Fatalf("roles after unknown-role patch=%v want [viewer]", got)
	}

	// Missing roles field -> 400; invalid id -> 400.
	rec = patch(target, `{}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing roles status=%d want 400", rec.Code)
	}
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/not-a-uuid/roles", `{"roles":[]}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid id status=%d want 400", rec.Code)
	}

	// Caller without user.manage -> 403.
	plain := makeScopedActor(p11SeedUser(t, pool, "p11-guard-plain"), "user.read")
	rec = patch(target, `{"roles":["viewer"]}`, plain)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no-manage status=%d want 403", rec.Code)
	}

	// Self-revoke of super_admin -> 409.
	rec = patch(adminID, `{"roles":["viewer"]}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("self-revoke status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if got := p11GlobalRoles(t, pool, adminID); !equalStrings(got, []string{"super_admin"}) {
		t.Fatalf("admin roles after self-revoke=%v want [super_admin]", got)
	}

	// Last super_admin: the admin is the only global super_admin, so
	// revoking it from ANOTHER user who also holds it is impossible to
	// set up without a second holder — instead prove the guard on a lone
	// holder who is not the actor: make the target the only holder by
	// first moving the actor's own grant away in the DB (test-only setup
	// bypassing the guard), then attempt the revoke as the actor.
	lone := p11SeedUser(t, pool, "p11-lone-super")
	p11GlobalRole(t, pool, lone, "super_admin")
	if _, err := pool.Exec(ctx,
		`UPDATE user_roles SET status='inactive', deleted_at=NOW()
		  WHERE user_id=$1 AND role_id=(SELECT id FROM roles WHERE name='super_admin')
		    AND facility_id IS NULL AND organization_id IS NULL`, adminID); err != nil {
		t.Fatalf("strip admin super_admin: %v", err)
	}
	rec = patch(lone, `{"roles":["viewer"]}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("last-super_admin status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if got := p11GlobalRoles(t, pool, lone); !equalStrings(got, []string{"super_admin"}) {
		t.Fatalf("lone roles after denied patch=%v want [super_admin]", got)
	}
	// With a second holder present, the same revoke succeeds.
	second := p11SeedUser(t, pool, "p11-second-super")
	p11GlobalRole(t, pool, second, "super_admin")
	rec = patch(lone, `{"roles":["viewer"]}`, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("second-holder revoke status=%d want 200: %s", rec.Code, rec.Body.String())
	}

	// Disabled user -> 409; soft-deleted user -> 404.
	disabled := p11SeedUser(t, pool, "p11-disabled")
	if _, err := pool.Exec(ctx,
		`UPDATE app_users SET status='disabled' WHERE id=$1`, disabled); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	rec = patch(disabled, `{"roles":["viewer"]}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("disabled status=%d want 409", rec.Code)
	}
	deleted := p11SeedUser(t, pool, "p11-deleted")
	if _, err := pool.Exec(ctx,
		`UPDATE app_users SET deleted_at=NOW() WHERE id=$1`, deleted); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	rec = patch(deleted, `{"roles":["viewer"]}`, admin)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted status=%d want 404", rec.Code)
	}
	rec = dispatchP11(h, http.MethodGet, "/api/v1/admin/users/"+deleted, "", admin)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted get status=%d want 404", rec.Code)
	}
}

// TestAdminUsers_SelfDenialsWithAudit is the regression test for the
// UpdateUserRoles audit deadlock: with the audit service wired (as in
// production), a denial on the actor's OWN account used to hang until
// the client disconnected. The handler's transaction holds FOR UPDATE
// on the target row while the audit insert needs an FK share lock on
// the actor's row; when actor == target those are the same row. The
// fix rolls the transaction back before logging. Each PATCH runs with
// a watchdog so a regression fails fast instead of hanging the suite.
func TestAdminUsers_SelfDenialsWithAudit(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	adminID, admin := p11SuperAdmin(t, pool, "p11-admin-self-audit")
	h := p11Handler(pool, true)

	// patchTimed runs the role PATCH in a goroutine: without the fix
	// the call never returns (deadlock), so fail fast instead of
	// hanging the suite.
	patchTimed := func(target, body string) *httptest.ResponseRecorder {
		t.Helper()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/roles", body, admin)
		}()
		select {
		case rec := <-done:
			return rec
		case <-time.After(10 * time.Second):
			t.Fatalf("PATCH /admin/users/%s/roles did not return within 10s (audit deadlock?)", target)
			return nil
		}
	}

	// Self-revoke -> 409, promptly, roles unchanged, audit row landed.
	rec := patchTimed(adminID, `{"roles":["viewer"]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("self-revoke status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if got := p11GlobalRoles(t, pool, adminID); !equalStrings(got, []string{"super_admin"}) {
		t.Fatalf("admin roles after self-revoke=%v want [super_admin]", got)
	}
	var denied int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events
		  WHERE action = 'user.roles.update' AND resource_id = $1
		    AND metadata ->> 'status' = 'denied'`, adminID).Scan(&denied); err != nil {
		t.Fatalf("count denied audit events: %v", err)
	}
	if denied < 1 {
		t.Fatalf("denied audit events=%d want >= 1", denied)
	}

	// Unknown role on one's own account -> 400, promptly (same
	// deadlock class: actor == target, transaction open, audit insert).
	rec = patchTimed(adminID, `{"roles":["no_such_role"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("self unknown-role status=%d want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminOrganizations_CreateUpdate(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	_ = ctx

	_, admin := p11SuperAdmin(t, pool, "p11-admin-org")
	h := p11Handler(pool, true)

	// Create -> 201 with the created row.
	rec := dispatchP11(h, http.MethodPost, "/api/v1/admin/organizations",
		`{"name":"Org Uji P11","region":"Jawa Barat"}`, admin)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data organizationResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created org: %v", err)
	}
	if created.Data.Name != "Org Uji P11" || !created.Data.IsActive {
		t.Fatalf("created org=%+v", created.Data)
	}
	orgID := created.Data.ID

	// Duplicate name -> 409.
	rec = dispatchP11(h, http.MethodPost, "/api/v1/admin/organizations",
		`{"name":"Org Uji P11","region":"Banten"}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate create status=%d want 409", rec.Code)
	}

	// Validation -> 400.
	rec = dispatchP11(h, http.MethodPost, "/api/v1/admin/organizations",
		`{"name":"","region":"Banten"}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty name status=%d want 400", rec.Code)
	}

	// Caller without organization.manage -> 403.
	plain := makeScopedActor(p11SeedUser(t, pool, "p11-org-plain"), "organization.read")
	rec = dispatchP11(h, http.MethodPost, "/api/v1/admin/organizations",
		`{"name":"Org Lain","region":"Banten"}`, plain)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no-manage create status=%d want 403", rec.Code)
	}

	// An org-scoped organization_admin holds organization.manage but may
	// NOT create organizations: creation is outside every org scope.
	orgAdminID := p11SeedUser(t, pool, "p11-org-admin")
	seedOrgScopedRole(ctx, pool, orgAdminID, "organization_admin", orgID, orgAdminPermissions())
	orgAdmin := dbScopedActor(t, pool, orgAdminID)
	if !orgAdmin.HasPermission("organization.manage") {
		t.Fatalf("org admin fixture lacks organization.manage: %v", orgAdmin.Permissions)
	}
	rec = dispatchP11(h, http.MethodPost, "/api/v1/admin/organizations",
		`{"name":"Org Sibling","region":"Banten"}`, orgAdmin)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("org-scoped create status=%d want 403", rec.Code)
	}

	// Update own org as the org-scoped admin -> 200 (in scope).
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/organizations/"+orgID,
		`{"region":"DKI Jakarta"}`, orgAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("org-scoped update status=%d want 200: %s", rec.Code, rec.Body.String())
	}

	// Update as super_admin -> 200; duplicate name -> 409; unknown -> 404.
	rec = dispatchP11(h, http.MethodPost, "/api/v1/admin/organizations",
		`{"name":"Org Kedua P11","region":"Banten"}`, admin)
	if rec.Code != http.StatusCreated {
		t.Fatalf("second create status=%d: %s", rec.Code, rec.Body.String())
	}
	var second struct {
		Data organizationResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second org: %v", err)
	}
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/organizations/"+orgID,
		`{"name":"Org Kedua P11"}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate update status=%d want 409", rec.Code)
	}
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/organizations/"+uuid.NewString(),
		`{"name":"Tidak Ada"}`, admin)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown update status=%d want 404", rec.Code)
	}
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/organizations/"+orgID,
		`{}`, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no-field update status=%d want 400", rec.Code)
	}
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/organizations/"+orgID,
		`{"name":"Org Uji P11 Baru","is_active":false}`, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d: %s", rec.Code, rec.Body.String())
	}
	var updated struct {
		Data organizationResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated org: %v", err)
	}
	if updated.Data.Name != "Org Uji P11 Baru" || updated.Data.IsActive {
		t.Fatalf("updated org=%+v", updated.Data)
	}

	// Sibling-org admin updating an org outside its scope -> 404.
	siblingOrgID := second.Data.ID
	siblingAdminID := p11SeedUser(t, pool, "p11-org-admin-sibling")
	seedOrgScopedRole(ctx, pool, siblingAdminID, "organization_admin", siblingOrgID, orgAdminPermissions())
	siblingAdmin := dbScopedActor(t, pool, siblingAdminID)
	rec = dispatchP11(h, http.MethodPatch, "/api/v1/admin/organizations/"+orgID,
		`{"region":"Banten"}`, siblingAdmin)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("sibling update status=%d want 404", rec.Code)
	}

	// Audit: create + update events recorded.
	var auditCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events
		  WHERE action IN ('organization.created','organization.updated')
		    AND resource_id = $1`, orgID).Scan(&auditCount); err != nil {
		t.Fatalf("query org audit: %v", err)
	}
	if auditCount < 2 {
		t.Fatalf("org audit events=%d want >= 2", auditCount)
	}
}

func TestAdminUsers_MiddlewareMatrix(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()

	_, admin := p11SuperAdmin(t, pool, "p11-admin-matrix")
	target := p11SeedUser(t, pool, "p11-matrix-target")
	h := p11Handler(pool, false)

	// The real mux wiring for the new routes, behind the same middleware
	// chain production uses: DenyByDefault -> AuthProvider ->
	// RequirePermission. registerAdminRoutes itself lives in main and is
	// not importable here, so the mux below mirrors it exactly.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/admin/users", h.UsersRouter)
	mux.HandleFunc("/api/v1/admin/users/", h.UsersRouter)
	mux.HandleFunc("/api/v1/admin/roles", h.RolesRouter)
	mux.HandleFunc("/api/v1/admin/organizations", h.OrganizationsRouter)
	mux.HandleFunc("/api/v1/admin/organizations/", h.OrganizationsRouter)

	run := func(actor identity.Actor, method, path, body string) *httptest.ResponseRecorder {
		provider := &staticActorProvider{actor: actor}
		chain := router.DenyByDefault(auth.Middleware(provider)(identity.RequirePermission(mux)))
		req := httptest.NewRequest(method, path, nil)
		if body != "" {
			req.Body = nopCloser{Reader: stringReader(body)}
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated -> 403 (missing actor).
	rec := run(identity.Actor{}, http.MethodGet, "/api/v1/admin/users", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated list status=%d want 403", rec.Code)
	}
	// Wrong permission -> 403.
	viewer := makeScopedActor(p11SeedUser(t, pool, "p11-matrix-viewer"), "queue.read")
	rec = run(viewer, http.MethodGet, "/api/v1/admin/users", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong-permission list status=%d want 403", rec.Code)
	}
	// Correct permission -> 200, handler reached.
	rec = run(admin, http.MethodGet, "/api/v1/admin/users", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("correct-permission list status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	// user.read does not authorize a role write -> 403. (The admin actor
	// holds user.manage via the 0018 grant, so it is the wrong shape for
	// this negative; the read-only actor below is the real probe.)
	reader := makeScopedActor(p11SeedUser(t, pool, "p11-matrix-reader"), "user.read")
	rec = run(reader, http.MethodPatch, "/api/v1/admin/users/"+target+"/roles", `{"roles":[]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only patch status=%d want 403", rec.Code)
	}
	rec = run(reader, http.MethodPost, "/api/v1/admin/organizations", `{"name":"X","region":"Y"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only org create status=%d want 403", rec.Code)
	}
	rec = run(reader, http.MethodGet, "/api/v1/admin/roles", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("read-only roles status=%d want 200", rec.Code)
	}
	// Undeclared route -> 401 from DenyByDefault.
	rec = run(admin, http.MethodDelete, "/api/v1/admin/users/"+target, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unlisted DELETE status=%d want 401", rec.Code)
	}
}
