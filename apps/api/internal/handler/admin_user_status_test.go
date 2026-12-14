package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// ---------------------------------------------------------------------------
// User disable/enable (offboarding petugas).
//
// The enforcement points predate this file and are NOT re-implemented here:
//   - login: the Better Auth session.create.before hook refuses to mint a
//     session unless app_users.status = 'active' (identity-status.ts,
//     proven by identity-status.test.ts + the DB integration test);
//   - already-issued JWTs: the Go RBAC resolver re-resolves permissions
//     from the DB on EVERY request and filters status = 'active', so a
//     token minted before the disable resolves to zero permissions and an
//     empty AppUserID the moment the row flips. Permissions never come
//     from token claims (AUDIT-101), so there is no token-side cache to
//     wait out.
//
// What was missing is any way to flip the status: no endpoint, no UI, only
// manual SQL. These tests cover the flip itself, its guards, and the
// resolver consequence of the flip (the old-token proof).
// ---------------------------------------------------------------------------

func userStatusOf(t *testing.T, pool *pgxpool.Pool, appUserID string) (string, *time.Time) {
	t.Helper()
	var status string
	var disabledAt *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT status, disabled_at FROM app_users WHERE id = $1`, appUserID,
	).Scan(&status, &disabledAt); err != nil {
		t.Fatalf("read user status: %v", err)
	}
	return status, disabledAt
}

func auditActionCount(t *testing.T, pool *pgxpool.Pool, action, resourceID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action = $1 AND resource_id = $2`,
		action, resourceID).Scan(&n); err != nil {
		t.Fatalf("count audit %s: %v", action, err)
	}
	return n
}

// TestAdminUsers_DisableEnableLifecycle proves the flip, idempotency,
// audit rows, role preservation, and — the old-token proof — that the
// RBAC resolver (which the JWT provider consults on every request)
// returns zero permissions and no AppUserID while disabled, and the
// full grant set again after enable.
func TestAdminUsers_DisableEnableLifecycle(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	_, admin := p11SuperAdmin(t, pool, "disable-admin")
	target := p11SeedUser(t, pool, "disable-target")
	p11GlobalRole(t, pool, target, "operator")
	h := p11Handler(pool, true)
	disable := func(actor identity.Actor) *httptest.ResponseRecorder {
		return dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/disable", "", actor)
	}
	enable := func(actor identity.Actor) *httptest.ResponseRecorder {
		return dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/enable", "", actor)
	}
	resolve := func() auth.ResolvedPermissions {
		t.Helper()
		perms, err := auth.NewRBACResolver(pool).Resolve(ctx, "disable-target")
		if err != nil {
			t.Fatalf("resolve target: %v", err)
		}
		return perms
	}

	// Baseline: the target resolves with permissions before the flip.
	if before := resolve(); len(before.Permissions) == 0 || before.AppUserID != target {
		t.Fatalf("baseline resolve=%+v want permissions and AppUserID=%s", before, target)
	}

	// Disable -> 200, status/disabled_at flipped, roles preserved.
	rec := disable(admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	if u := decodeP11User(t, rec.Body.Bytes()); u.Status != "disabled" || u.DisabledAt == nil {
		t.Fatalf("disable response=%+v want status=disabled with disabled_at", u)
	}
	if status, disabledAt := userStatusOf(t, pool, target); status != "disabled" || disabledAt == nil {
		t.Fatalf("db status=%q disabled_at=%v want disabled with timestamp", status, disabledAt)
	}
	if got := p11GlobalRoles(t, pool, target); !equalStrings(got, []string{"operator"}) {
		t.Fatalf("roles after disable=%v want [operator] (preserved)", got)
	}
	if n := auditActionCount(t, pool, "user.disabled", target); n != 1 {
		t.Fatalf("user.disabled audit rows=%d want 1", n)
	}

	// Old-token proof: a JWT minted before the disable carries only the
	// subject; the per-request resolver now returns nothing for it.
	if after := resolve(); len(after.Permissions) != 0 || after.AppUserID != "" {
		t.Fatalf("resolve while disabled=%+v want zero permissions, empty AppUserID", after)
	}

	// Idempotent: disabling again is 200 with the same state and writes
	// no second transition audit row.
	rec = disable(admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("second disable status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	if n := auditActionCount(t, pool, "user.disabled", target); n != 1 {
		t.Fatalf("user.disabled audit rows after idempotent disable=%d want 1", n)
	}

	// Enable -> 200, status back, disabled_at cleared, permissions back.
	rec = enable(admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	if u := decodeP11User(t, rec.Body.Bytes()); u.Status != "active" || u.DisabledAt != nil {
		t.Fatalf("enable response=%+v want status=active without disabled_at", u)
	}
	if status, disabledAt := userStatusOf(t, pool, target); status != "active" || disabledAt != nil {
		t.Fatalf("db status=%q disabled_at=%v want active, nil", status, disabledAt)
	}
	if n := auditActionCount(t, pool, "user.enabled", target); n != 1 {
		t.Fatalf("user.enabled audit rows=%d want 1", n)
	}
	if back := resolve(); len(back.Permissions) == 0 || back.AppUserID != target {
		t.Fatalf("resolve after enable=%+v want permissions and AppUserID=%s", back, target)
	}

	// Idempotent enable: 200, no second transition row.
	rec = enable(admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("second enable status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	if n := auditActionCount(t, pool, "user.enabled", target); n != 1 {
		t.Fatalf("user.enabled audit rows after idempotent enable=%d want 1", n)
	}
}

// TestAdminUsers_DisableGuards covers self-disable, the last active
// super_admin, missing permission, and missing/deleted targets. The
// self-disable runs with the audit service wired and a watchdog: it is
// the same actor==target shape that deadlocked UpdateUserRoles.
func TestAdminUsers_DisableGuards(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	adminID, admin := p11SuperAdmin(t, pool, "disable-guard-admin")
	h := p11Handler(pool, true)
	patch := func(target, suffix string, actor identity.Actor) *httptest.ResponseRecorder {
		return dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/"+target+"/"+suffix, "", actor)
	}

	// Self-disable -> 409 promptly, still active, denial audited.
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- patch(adminID, "disable", admin) }()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("self-disable did not return within 10s (audit deadlock?)")
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("self-disable status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if status, _ := userStatusOf(t, pool, adminID); status != "active" {
		t.Fatalf("admin status after self-disable=%q want active", status)
	}
	var denied int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events
		  WHERE action = 'user.disabled' AND resource_id = $1
		    AND metadata ->> 'status' = 'denied'`, adminID).Scan(&denied); err != nil {
		t.Fatalf("count denied audit: %v", err)
	}
	if denied < 1 {
		t.Fatalf("denied user.disabled audit rows=%d want >= 1", denied)
	}

	// Caller without user.manage -> 403 on both endpoints.
	target := p11SeedUser(t, pool, "disable-guard-target")
	plain := makeScopedActor(p11SeedUser(t, pool, "disable-guard-plain"), "user.read")
	if rec := patch(target, "disable", plain); rec.Code != http.StatusForbidden {
		t.Fatalf("no-manage disable status=%d want 403", rec.Code)
	}
	if rec := patch(target, "enable", plain); rec.Code != http.StatusForbidden {
		t.Fatalf("no-manage enable status=%d want 403", rec.Code)
	}
	if status, _ := userStatusOf(t, pool, target); status != "active" {
		t.Fatalf("target status after denied disable=%q want active", status)
	}

	// Unknown -> 404; soft-deleted -> 404; invalid id -> 400.
	if rec := patch(uuid.NewString(), "disable", admin); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown disable status=%d want 404", rec.Code)
	}
	deleted := p11SeedUser(t, pool, "disable-guard-deleted")
	if _, err := pool.Exec(ctx,
		`UPDATE app_users SET deleted_at=NOW() WHERE id=$1`, deleted); err != nil {
		t.Fatalf("soft-delete user: %v", err)
	}
	if rec := patch(deleted, "disable", admin); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted disable status=%d want 404", rec.Code)
	}
	if rec := patch(deleted, "enable", admin); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted enable status=%d want 404", rec.Code)
	}
	if rec := dispatchP11(h, http.MethodPatch, "/api/v1/admin/users/not-a-uuid/disable", "", admin); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid id disable status=%d want 400", rec.Code)
	}

	// Last active super_admin: strip the actor's own grant in the DB
	// (test-only, bypassing the guard) so the target is the only active
	// global super_admin; disabling them must 409. With a second active
	// holder present the same disable succeeds. A DISABLED holder does
	// not count toward the guard.
	lone := p11SeedUser(t, pool, "disable-lone-super")
	p11GlobalRole(t, pool, lone, "super_admin")
	if _, err := pool.Exec(ctx,
		`UPDATE user_roles SET status='inactive', deleted_at=NOW()
		  WHERE user_id=$1 AND role_id=(SELECT id FROM roles WHERE name='super_admin')
		    AND facility_id IS NULL AND organization_id IS NULL`, adminID); err != nil {
		t.Fatalf("strip admin super_admin: %v", err)
	}
	if rec := patch(lone, "disable", admin); rec.Code != http.StatusConflict {
		t.Fatalf("last super_admin disable status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	if status, _ := userStatusOf(t, pool, lone); status != "active" {
		t.Fatalf("lone status after denied disable=%q want active", status)
	}
	second := p11SeedUser(t, pool, "disable-second-super")
	p11GlobalRole(t, pool, second, "super_admin")
	if rec := patch(second, "disable", admin); rec.Code != http.StatusOK {
		t.Fatalf("second holder disable status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	// second is now disabled, so lone is again the last ACTIVE holder.
	if rec := patch(lone, "disable", admin); rec.Code != http.StatusConflict {
		t.Fatalf("lone disable with only a disabled peer status=%d want 409: %s", rec.Code, rec.Body.String())
	}
	// Re-enabling the peer restores the safety margin.
	if rec := patch(second, "enable", admin); rec.Code != http.StatusOK {
		t.Fatalf("second holder enable status=%d want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := patch(lone, "disable", admin); rec.Code != http.StatusOK {
		t.Fatalf("lone disable with active peer status=%d want 200: %s", rec.Code, rec.Body.String())
	}
}
