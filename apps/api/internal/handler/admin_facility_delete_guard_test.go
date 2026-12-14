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
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/auth"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// DEFECT 3 (8 Des 2026): the facility delete guard counted audit_events —
// and every facility ever created carries its own facility.created row —
// so hard DELETE could never succeed for any facility. The guard also
// counted notification_outbox rows and daily_queue_counters (both survive
// deletion or carry no record), counted revoked role grants, and the
// denied path logged its audit event while the guard transaction still
// held SELECT ... FOR UPDATE on the facility row: the audit FK check
// needs FOR KEY SHARE on that same row, which conflicts, so the log
// blocked until the request context was cancelled — the lock then held
// every later DELETE/deactivate on the facility until its 10 s timeout.
//
// These tests wire a REAL audit service (scopedHandler does not), because
// with audit disabled logAccess is a no-op and neither the guard bug nor
// the lock interaction is exercised at all.

// deleteGuardSetup seeds one facility plus a global super_admin actor and
// returns a handler with the audit service attached (like production),
// plus call helpers for DeleteFacility and DeactivateFacility.
func deleteGuardSetup(t *testing.T, pool *pgxpool.Pool) (*AdminHandler, identity.Actor, func(string) *httptest.ResponseRecorder, func(string) *httptest.ResponseRecorder) {
	t.Helper()
	ctx := context.Background()
	appUserID := uuid.NewString()
	if err := seedAppUser(ctx, pool, appUserID, "delete-guard"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}
	h := NewAdminHandler(pool).
		WithAudit(audit.NewService(pool)).
		WithFacilityScopeResolver(auth.NewDBFacilityScope(pool))
	actor := dbScopedActor(t, pool, appUserID)
	call := func(method string, fn func(http.ResponseWriter, *http.Request)) func(string) *httptest.ResponseRecorder {
		return func(path string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, path, strings.NewReader(""))
			req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
			rec := httptest.NewRecorder()
			fn(rec, req)
			return rec
		}
	}
	return h, actor, call(http.MethodDelete, h.DeleteFacility), call(http.MethodPatch, h.DeactivateFacility)
}

func deleteGuardFacility(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	facilityID := uuid.NewString()
	if err := seedFacilityByName(context.Background(), pool, facilityID, name); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	return facilityID
}

// deleteGuardAuditRows returns the (event_hash, previous_hash) pairs of the
// audit rows still pointing at the facility, in chain order.
func deleteGuardAuditRows(t *testing.T, pool *pgxpool.Pool, facilityID string) [][2]string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT event_hash, COALESCE(previous_hash, '') FROM audit_events
		  WHERE facility_id = $1 ORDER BY occurred_at, id`, facilityID)
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var h, p string
		if err := rows.Scan(&h, &p); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		out = append(out, [2]string{h, p})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("audit rows: %v", err)
	}
	return out
}

// TestFacilityDeleteGuard_AuditOnlyDeletes is the FTB case from production:
// a facility whose only related rows are its own audit trail deletes with
// 200. Since chain v2 (migration 0022) the audit rows survive the delete
// completely unmutated — facility_id and the facility_label snapshot stay
// exactly as written (the old ON DELETE SET NULL rewrote history), their
// event_hash values byte-identical, the previous_hash chain still linked,
// and the whole chain verifies — the delete destroys no history.
func TestFacilityDeleteGuard_AuditOnlyDeletes(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityID := deleteGuardFacility(t, pool, "Delete Guard Audit Only")
	_, _, callDelete, _ := deleteGuardSetup(t, pool)

	// Two audit rows written through the real audit service, as production
	// writes them: facility.created on creation, then a later update.
	auditSvc := audit.NewService(pool)
	auditSvc.LogEvent(ctx, audit.Event{
		Action: "facility.created", ResourceType: "facility",
		FacilityID: facilityID, ActorType: "system",
		Metadata: map[string]any{"status": "ok"},
	})
	auditSvc.LogEvent(ctx, audit.Event{
		Action: "facility.updated", ResourceType: "facility",
		FacilityID: facilityID, ActorType: "system",
		Metadata: map[string]any{"status": "ok"},
	})
	before := deleteGuardAuditRows(t, pool, facilityID)
	if len(before) != 2 {
		t.Fatalf("seeded audit rows: got %d want 2", len(before))
	}
	if before[1][1] != before[0][0] {
		t.Fatalf("seeded chain is broken before the delete: row2 previous_hash %q != row1 event_hash %q", before[1][1], before[0][0])
	}

	rec := callDelete("/api/v1/admin/facilities/" + facilityID)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete audit-only facility: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if facilityExists(t, pool, facilityID) {
		t.Fatal("delete returned 200 but the row is still there")
	}

	// The audit rows are still there, unmutated: facility_id intact (no
	// FK left to SET NULL it) and the name snapshot preserved.
	var remaining int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE event_hash = ANY($1)`,
		[]string{before[0][0], before[1][0]}).Scan(&remaining); err != nil {
		t.Fatalf("count surviving audit rows: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("surviving audit rows: got %d want 2 (hashes %v)", remaining, before)
	}
	var stillLinked int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE facility_id = $3 AND facility_label IS NOT NULL AND event_hash = $1 AND previous_hash = $2`,
		before[1][0], before[0][0], facilityID).Scan(&stillLinked); err != nil {
		t.Fatalf("check surviving chain link: %v", err)
	}
	if stillLinked != 1 {
		t.Fatal("audit hash chain broke across the delete: row2 no longer links to row1, or facility_id/label was mutated")
	}
	if rep, err := audit.VerifyChain(ctx, pool); err != nil || !rep.OK {
		t.Fatalf("chain does not verify after facility delete: rep=%+v err=%v", rep, err)
	}

	// The delete's own audit record survives too: the handler writes it
	// with a NULL facility_id and the id in the detail (unchanged
	// behaviour; chain v2 dropped the FK, so this is now a choice, not
	// a constraint).
	var okLogged int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'facility.deleted'
		  AND metadata->>'status' = 'ok' AND metadata->>'detail' = $1 AND facility_id IS NULL`,
		facilityID).Scan(&okLogged); err != nil {
		t.Fatalf("count delete-ok audit rows: %v", err)
	}
	if okLogged != 1 {
		t.Fatalf("delete-ok audit rows: got %d want 1", okLogged)
	}
}

// TestFacilityDeleteGuard_ActiveAppointmentStillBlocked proves the guard
// still refuses a facility with live patient data — and, with the audit
// service wired, that the 409 actually returns instead of hanging on the
// audit write (the pre-fix denied path blocked forever on the guard
// transaction's FOR UPDATE lock).
func TestFacilityDeleteGuard_ActiveAppointmentStillBlocked(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityID := deleteGuardFacility(t, pool, "Delete Guard Blocked")
	_, _, callDelete, _ := deleteGuardSetup(t, pool)

	unitID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO service_units (id, facility_id, name, code, description, is_active)
		 VALUES ($1, $2, 'Poli Test', 'PT', '', true)`, unitID, facilityID); err != nil {
		t.Fatalf("seed service unit: %v", err)
	}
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

	rec := callDelete("/api/v1/admin/facilities/" + facilityID)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete with active appointment: got %d want 409: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "janji temu") {
		t.Fatalf("409 body %q does not name the blocking janji temu", body)
	}
	if !strings.Contains(body, "Nonaktifkan") {
		t.Fatalf("409 body %q does not direct the operator to deactivate", body)
	}
	if !facilityExists(t, pool, facilityID) {
		t.Fatal("blocked delete removed the row")
	}
}

// TestFacilityDeleteGuard_NonBlockingChildren proves the other guard
// corrections: a facility whose only related rows are a pending
// notification, a daily queue counter, or a revoked role grant deletes
// with 200 — none of those is child data that needs the facility to
// keep existing.
func TestFacilityDeleteGuard_NonBlockingChildren(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	_, _, callDelete, _ := deleteGuardSetup(t, pool)

	seedGrant := func(facilityID, status string, deleted bool) {
		t.Helper()
		userID := uuid.NewString()
		if _, err := pool.Exec(ctx,
			`INSERT INTO app_users (id, email, status, subject)
			 VALUES ($1, $2, 'active', $3)`, userID, "guard-"+userID+"@example.test", "guard-user-"+userID); err != nil {
			t.Fatalf("seed grant user: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO roles (name, description, is_system)
			 VALUES ('facility_admin', 'test facility admin', true)
			 ON CONFLICT (name) DO NOTHING`); err != nil {
			t.Fatalf("seed grant role: %v", err)
		}
		deletedAt := "NULL"
		if deleted {
			deletedAt = "NOW()"
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO user_roles (user_id, role_id, facility_id, status, deleted_at)
			 SELECT $1, id, $2, $3, `+deletedAt+` FROM roles WHERE name = 'facility_admin'`,
			userID, facilityID, status); err != nil {
			t.Fatalf("seed role grant: %v", err)
		}
	}

	cases := []struct {
		name string
		seed func(facilityID string)
	}{
		{
			name: "pending notification",
			seed: func(facilityID string) {
				if _, err := pool.Exec(ctx,
					`INSERT INTO notification_outbox (facility_id, channel, template_key, subject,
						body_template, recipient_type, recipient_contact_masked, recipient_contact_hash, status)
					 VALUES ($1, 'dev', 'queue_called', 'Antrean dipanggil',
						'Antrean A-0001 siap', 'patient', '0812***0001',
						decode(repeat('ab', 32), 'hex'), 'pending')`, facilityID); err != nil {
					t.Fatalf("seed notification: %v", err)
				}
			},
		},
		{
			name: "daily queue counter",
			seed: func(facilityID string) {
				if _, err := pool.Exec(ctx,
					`INSERT INTO daily_queue_counters (facility_id, date, last_number)
					 VALUES ($1, '2026-12-08', 3)`, facilityID); err != nil {
					t.Fatalf("seed counter: %v", err)
				}
			},
		},
		{
			name: "inactive role grant",
			seed: func(facilityID string) { seedGrant(facilityID, "inactive", false) },
		},
		{
			name: "soft-deleted role grant",
			seed: func(facilityID string) { seedGrant(facilityID, "active", true) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facilityID := deleteGuardFacility(t, pool, "Delete Guard "+tc.name)
			tc.seed(facilityID)

			rec := callDelete("/api/v1/admin/facilities/" + facilityID)
			if rec.Code != http.StatusOK {
				t.Fatalf("delete with only %s: got %d want 200: %s", tc.name, rec.Code, rec.Body.String())
			}
			if facilityExists(t, pool, facilityID) {
				t.Fatalf("delete returned 200 but the row is still there (%s)", tc.name)
			}
		})
	}
}

// TestFacilityDeleteGuard_DeactivateEmptyIdempotent proves the deactivate
// path that hung in the browser test: an empty facility deactivates with
// 200, and deactivating it again still answers 200 with the state as it
// stands.
func TestFacilityDeleteGuard_DeactivateEmptyIdempotent(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityID := deleteGuardFacility(t, pool, "Delete Guard Deactivate")
	_, _, _, callDeactivate := deleteGuardSetup(t, pool)
	path := "/api/v1/admin/facilities/" + facilityID + "/deactivate"

	isActive := func() bool {
		t.Helper()
		var active bool
		if err := pool.QueryRow(ctx, `SELECT is_active FROM facilities WHERE id = $1`, facilityID).Scan(&active); err != nil {
			t.Fatalf("read is_active: %v", err)
		}
		return active
	}

	if rec := callDeactivate(path); rec.Code != http.StatusOK {
		t.Fatalf("deactivate: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if isActive() {
		t.Fatal("deactivate did not flip is_active to false")
	}
	if rec := callDeactivate(path); rec.Code != http.StatusOK {
		t.Fatalf("deactivate again: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	if isActive() {
		t.Fatal("idempotent deactivate flipped is_active back to true")
	}

	var body struct {
		Data map[string]string `json:"data"`
	}
	rec := callDeactivate(path)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode deactivate response: %v", err)
	}
	if body.Data["is_active"] != "false" {
		t.Fatalf("deactivate response is_active=%q want \"false\"", body.Data["is_active"])
	}
}
