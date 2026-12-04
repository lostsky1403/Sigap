package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// TestFacilityLifecycle_Reactivate proves P-15's first half: deactivation is
// no longer one-way. A facility deactivated by mistake — or a clinic that
// reopens — comes back with PATCH .../reactivate, and the round trip is
// visible in the row itself, not just the response body.
func TestFacilityLifecycle_Reactivate(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityID := uuid.NewString()
	appUserID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facilityID, "Lifecycle Reactivate"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	if err := seedAppUser(ctx, pool, appUserID, "lifecycle-reactivate"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}

	h := scopedHandler(pool)
	actor := dbScopedActor(t, pool, appUserID)
	call := func(method, path string, fn func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(""))
		req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
		rec := httptest.NewRecorder()
		fn(rec, req)
		return rec
	}
	isActive := func() bool {
		t.Helper()
		var active bool
		if err := pool.QueryRow(ctx, `SELECT is_active FROM facilities WHERE id = $1`, facilityID).Scan(&active); err != nil {
			t.Fatalf("read is_active: %v", err)
		}
		return active
	}

	deactivatePath := "/api/v1/admin/facilities/" + facilityID + "/deactivate"
	reactivatePath := "/api/v1/admin/facilities/" + facilityID + "/reactivate"

	if rec := call(http.MethodPatch, deactivatePath, h.DeactivateFacility); rec.Code != http.StatusOK {
		t.Fatalf("deactivate: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if isActive() {
		t.Fatal("deactivate did not flip is_active to false")
	}

	// The reactivation itself.
	rec := call(http.MethodPatch, reactivatePath, h.ReactivateFacility)
	if rec.Code != http.StatusOK {
		t.Fatalf("reactivate: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode reactivate response: %v", err)
	}
	if body.Data["is_active"] != "true" {
		t.Fatalf("reactivate response is_active=%q want \"true\"", body.Data["is_active"])
	}
	if !isActive() {
		t.Fatal("reactivate did not flip is_active back to true")
	}

	// Idempotent: reactivating an already-active facility still answers
	// 200 with the state as it stands, mirroring DeactivateFacility.
	if rec := call(http.MethodPatch, reactivatePath, h.ReactivateFacility); rec.Code != http.StatusOK {
		t.Fatalf("reactivate active: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if !isActive() {
		t.Fatal("idempotent reactivate changed is_active")
	}
}

// TestFacilityLifecycle_ReactivateFailClosed pins the refusal paths of the
// reactivate endpoint: unknown id, malformed id, and an actor scoped to a
// different facility all get 404/400 without touching the row.
func TestFacilityLifecycle_ReactivateFailClosed(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityA := uuid.NewString()
	facilityB := uuid.NewString()
	appUserID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facilityA, "Lifecycle A"); err != nil {
		t.Fatalf("seed facility A: %v", err)
	}
	if err := seedFacilityByName(ctx, pool, facilityB, "Lifecycle B"); err != nil {
		t.Fatalf("seed facility B: %v", err)
	}
	if err := seedAppUser(ctx, pool, appUserID, "lifecycle-reactivate-closed"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}

	h := scopedHandler(pool)
	globalActor := dbScopedActor(t, pool, appUserID)
	call := func(actor identity.Actor, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, path, strings.NewReader(""))
		req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
		rec := httptest.NewRecorder()
		h.ReactivateFacility(rec, req)
		return rec
	}

	unknown := uuid.NewString()
	if rec := call(globalActor, "/api/v1/admin/facilities/"+unknown+"/reactivate"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id: got %d want 404: %s", rec.Code, rec.Body.String())
	}
	if rec := call(globalActor, "/api/v1/admin/facilities/not-a-uuid/reactivate"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad uuid: got %d want 400: %s", rec.Code, rec.Body.String())
	}

	// A facility_admin scoped to B cannot reactivate A. The static scope
	// resolver answers without touching the database, so the handler is
	// built on a zero pool — exactly the fail-closed shape the scope
	// matrix tests use for DeactivateFacility.
	scoped := NewAdminHandler(&pgxpool.Pool{}).WithFacilityScopeResolver(staticFacilityScope{
		result: auth.FacilityScopeResult{IDs: []uuid.UUID{parseUUIDOrFail(t, facilityB)}},
	})
	scopedActor := makeScopedActor(uuid.NewString(), "facility.manage@"+facilityB)
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/facilities/"+facilityA+"/reactivate", strings.NewReader(""))
	req = req.WithContext(identity.ContextWithActor(req.Context(), scopedActor))
	rec := httptest.NewRecorder()
	scoped.ReactivateFacility(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope: got %d want 404: %s", rec.Code, rec.Body.String())
	}
}

func parseUUIDOrFail(t *testing.T, s string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(s)
	if err != nil {
		t.Fatalf("parse uuid %q: %v", s, err)
	}
	return id
}

// lifecycleSetup seeds one facility plus a global super_admin actor and
// returns the handler, the actor, and a call helper for DeleteFacility.
func lifecycleSetup(t *testing.T, pool *pgxpool.Pool) (*AdminHandler, identity.Actor, func(string) *httptest.ResponseRecorder) {
	t.Helper()
	ctx := context.Background()
	appUserID := uuid.NewString()
	if err := seedAppUser(ctx, pool, appUserID, "lifecycle-delete"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}
	h := scopedHandler(pool)
	actor := dbScopedActor(t, pool, appUserID)
	call := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, path, strings.NewReader(""))
		req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
		rec := httptest.NewRecorder()
		h.DeleteFacility(rec, req)
		return rec
	}
	return h, actor, call
}

func facilityExists(t *testing.T, pool *pgxpool.Pool, id string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM facilities WHERE id = $1)`, id).Scan(&exists); err != nil {
		t.Fatalf("facility exists check: %v", err)
	}
	return exists
}

// TestFacilityLifecycle_DeleteEmpty proves the happy path: a facility with
// zero history deletes with 200 and the row is really gone. Deleting it
// again answers 404.
func TestFacilityLifecycle_DeleteEmpty(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facilityID, "Lifecycle Delete Empty"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	_, _, call := lifecycleSetup(t, pool)
	path := "/api/v1/admin/facilities/" + facilityID

	if rec := call(path); rec.Code != http.StatusOK {
		t.Fatalf("delete empty: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if facilityExists(t, pool, facilityID) {
		t.Fatal("delete returned 200 but the row is still there")
	}
	if rec := call(path); rec.Code != http.StatusNotFound {
		t.Fatalf("delete again: got %d want 404: %s", rec.Code, rec.Body.String())
	}
}

// TestFacilityLifecycle_DeleteBlocked proves the guard: each kind of child
// data refuses the delete with 409, names the blocking data in Indonesian,
// and leaves the row standing. The table-driven cases each seed exactly one
// kind of child, so a missing count shows up as the wrong message.
func TestFacilityLifecycle_DeleteBlocked(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	_, _, call := lifecycleSetup(t, pool)

	seedUnit := func(facilityID string) string {
		t.Helper()
		unitID := uuid.NewString()
		if _, err := pool.Exec(ctx,
			`INSERT INTO service_units (id, facility_id, name, code, description, is_active)
			 VALUES ($1, $2, 'Poli Test', 'PT', '', true)`, unitID, facilityID); err != nil {
			t.Fatalf("seed service unit: %v", err)
		}
		return unitID
	}

	cases := []struct {
		name    string
		seed    func(facilityID string)
		wantSub string
	}{
		{
			name: "appointment",
			seed: func(facilityID string) {
				unitID := seedUnit(facilityID)
				scheduleID := uuid.NewString()
				if _, err := pool.Exec(ctx,
					`INSERT INTO practitioner_schedules (id, facility_id, practitioner_id, service_unit_id,
						schedule_date, start_time, end_time, slot_minutes, capacity_per_slot)
					 VALUES ($1, $2, NULL, $3, '2026-12-02', '08:00', '16:00', 30, 5)`,
					scheduleID, facilityID, unitID); err != nil {
					t.Fatalf("seed schedule: %v", err)
				}
				if _, err := pool.Exec(ctx,
					`INSERT INTO appointments (id, facility_id, service_unit_id, practitioner_id,
						practitioner_schedule_id, appointment_time, status, patient_display_name,
						patient_phone, checkin_code, notes, queue_ticket_id, checkin_at,
						completed_at, cancelled_at, created_at, updated_at)
					 VALUES ($1, $2, $3, NULL, $4, NOW() + INTERVAL '1 day', 'scheduled',
						'Pasien Uji', '081200000001', 'BLK001', '', NULL, NULL, NULL, NULL, NOW(), NOW())`,
					uuid.NewString(), facilityID, unitID, scheduleID); err != nil {
					t.Fatalf("seed appointment: %v", err)
				}
			},
			wantSub: "janji temu",
		},
		{
			name: "queue ticket",
			seed: func(facilityID string) {
				patientID := uuid.NewString()
				if _, err := pool.Exec(ctx,
					`INSERT INTO patients (id, full_name, phone, gender, date_of_birth)
					 VALUES ($1, 'Pasien Uji', '081200000002', 'L', NULL)`, patientID); err != nil {
					t.Fatalf("seed patient: %v", err)
				}
				if _, err := pool.Exec(ctx,
					`INSERT INTO queue_tickets (id, facility_id, patient_id, queue_number, formatted_number, status)
					 VALUES ($1, $2, $3, 1, 'BLK-0001', 'waiting')`,
					uuid.NewString(), facilityID, patientID); err != nil {
					t.Fatalf("seed queue ticket: %v", err)
				}
			},
			wantSub: "tiket antrean",
		},
		{
			name:    "service unit",
			seed:    func(facilityID string) { seedUnit(facilityID) },
			wantSub: "unit layanan",
		},
		{
			name: "schedule",
			seed: func(facilityID string) {
				unitID := seedUnit(facilityID)
				if _, err := pool.Exec(ctx,
					`INSERT INTO practitioner_schedules (id, facility_id, practitioner_id, service_unit_id,
						schedule_date, start_time, end_time, slot_minutes, capacity_per_slot)
					 VALUES ($1, $2, NULL, $3, '2026-12-02', '08:00', '16:00', 30, 5)`,
					uuid.NewString(), facilityID, unitID); err != nil {
					t.Fatalf("seed schedule: %v", err)
				}
			},
			wantSub: "jadwal",
		},
		{
			name: "practitioner",
			seed: func(facilityID string) {
				if _, err := pool.Exec(ctx,
					`INSERT INTO practitioners (id, facility_id, display_name, role, is_active)
					 VALUES ($1, $2, 'Dokter Uji', 'doctor', true)`,
					uuid.NewString(), facilityID); err != nil {
					t.Fatalf("seed practitioner: %v", err)
				}
			},
			wantSub: "praktisi",
		},
		{
			name: "audit row",
			seed: func(facilityID string) {
				if _, err := pool.Exec(ctx,
					`INSERT INTO audit_events (actor_type, action, resource_type, facility_id, metadata)
					 VALUES ('system', 'facility.updated', 'facility', $1, '{}')`, facilityID); err != nil {
					t.Fatalf("seed audit row: %v", err)
				}
			},
			wantSub: "riwayat audit",
		},
		{
			name: "role grant",
			seed: func(facilityID string) {
				userID := uuid.NewString()
				if _, err := pool.Exec(ctx,
					`INSERT INTO app_users (id, email, status, subject)
					 VALUES ($1, 'grant@example.test', 'active', 'grant-user')`, userID); err != nil {
					t.Fatalf("seed grant user: %v", err)
				}
				if _, err := pool.Exec(ctx,
					`INSERT INTO roles (name, description, is_system)
					 VALUES ('facility_admin', 'test facility admin', true)
					 ON CONFLICT (name) DO NOTHING`); err != nil {
					t.Fatalf("seed grant role: %v", err)
				}
				if _, err := pool.Exec(ctx,
					`INSERT INTO user_roles (user_id, role_id, facility_id, status, deleted_at)
					 SELECT $1, id, $2, 'active', NULL FROM roles WHERE name = 'facility_admin'`,
					userID, facilityID); err != nil {
					t.Fatalf("seed role grant: %v", err)
				}
			},
			wantSub: "penugasan peran",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facilityID := uuid.NewString()
			if err := seedFacilityByName(ctx, pool, facilityID, "Lifecycle Blocked "+tc.name); err != nil {
				t.Fatalf("seed facility: %v", err)
			}
			tc.seed(facilityID)

			rec := call("/api/v1/admin/facilities/" + facilityID)
			if rec.Code != http.StatusConflict {
				t.Fatalf("delete blocked by %s: got %d want 409: %s", tc.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantSub) {
				t.Fatalf("409 body %q does not name %q", rec.Body.String(), tc.wantSub)
			}
			if !strings.Contains(rec.Body.String(), "Nonaktifkan") {
				t.Fatalf("409 body %q does not direct the operator to deactivate", rec.Body.String())
			}
			if !facilityExists(t, pool, facilityID) {
				t.Fatalf("blocked delete removed the row for %s", tc.name)
			}
		})
	}
}

// TestFacilityLifecycle_DeleteFailClosed pins the refusal paths of the
// delete endpoint: unknown id, malformed id, and an actor scoped to a
// different facility all get 404/400 without touching the row.
func TestFacilityLifecycle_DeleteFailClosed(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityA := uuid.NewString()
	facilityB := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facilityA, "Lifecycle A"); err != nil {
		t.Fatalf("seed facility A: %v", err)
	}
	if err := seedFacilityByName(ctx, pool, facilityB, "Lifecycle B"); err != nil {
		t.Fatalf("seed facility B: %v", err)
	}
	_, _, call := lifecycleSetup(t, pool)

	unknown := uuid.NewString()
	if rec := call("/api/v1/admin/facilities/" + unknown); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id: got %d want 404: %s", rec.Code, rec.Body.String())
	}
	if rec := call("/api/v1/admin/facilities/not-a-uuid"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad uuid: got %d want 400: %s", rec.Code, rec.Body.String())
	}

	scoped := NewAdminHandler(&pgxpool.Pool{}).WithFacilityScopeResolver(staticFacilityScope{
		result: auth.FacilityScopeResult{IDs: []uuid.UUID{parseUUIDOrFail(t, facilityB)}},
	})
	scopedActor := makeScopedActor(uuid.NewString(), "facility.manage@"+facilityB)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/facilities/"+facilityA, strings.NewReader(""))
	req = req.WithContext(identity.ContextWithActor(req.Context(), scopedActor))
	rec := httptest.NewRecorder()
	scoped.DeleteFacility(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope: got %d want 404: %s", rec.Code, rec.Body.String())
	}
	if !facilityExists(t, pool, facilityA) {
		t.Fatal("out-of-scope delete removed the row")
	}
}

// TestFacilityLifecycle_FacilitiesRouterDelete proves the router dispatches
// DELETE to DeleteFacility: without the FacilitiesRouter case the method
// falls through to 405, which is exactly how a missing case would surface
// in production (the mux matches the path; only the handler decides).
func TestFacilityLifecycle_FacilitiesRouterDelete(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityID := uuid.NewString()
	if err := seedFacilityByName(ctx, pool, facilityID, "Lifecycle Router"); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	appUserID := uuid.NewString()
	if err := seedAppUser(ctx, pool, appUserID, "lifecycle-router"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}

	h := scopedHandler(pool)
	actor := dbScopedActor(t, pool, appUserID)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/facilities/"+facilityID, strings.NewReader(""))
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	h.FacilitiesRouter(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("router DELETE: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if facilityExists(t, pool, facilityID) {
		t.Fatal("router DELETE returned 200 but the row is still there")
	}
}

// TestDescribeBlockingChildren is the unit half of the delete guard: the
// message names every blocking kind and is empty when nothing blocks.
func TestDescribeBlockingChildren(t *testing.T) {
	if got := describeBlockingChildren(facilityChildCounts{}); got != "" {
		t.Fatalf("empty counts: got %q want empty", got)
	}
	got := describeBlockingChildren(facilityChildCounts{appointments: 1, queueTickets: 2, auditEvents: 1})
	want := "masih memiliki 1 janji temu, 2 tiket antrean, 1 riwayat audit"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
