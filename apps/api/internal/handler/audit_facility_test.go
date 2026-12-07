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

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/identity"
	"github.com/sigap/sigap/apps/api/internal/limiter"
)

// ---------------------------------------------------------------------------
// P-18 follow-up: audit facility_id threading.
//
// The P-18 scratch E2E found the audit list's facility_id filter nearly
// dead live: only queue.generate ever populated facility_id, because
// logAccess and the other audit helpers never received one. This test pins
// the fix at the writer level — every facility-scoped write path must carry
// the facility UUID into audit_events.facility_id, so the reader's filter
// returns the events it promises. Multi-facility lists stay NULL by design.
// ---------------------------------------------------------------------------

func TestAuditFacilityID_Threaded(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	auditSvc := audit.NewService(pool)

	orgID := uuid.NewString()
	facA := uuid.NewString()
	facB := uuid.NewString()
	unitA := uuid.NewString()
	seedOrganization(ctx, pool, orgID, "Audit Facility Org", "Jawa Barat")
	seedOrgFacility(ctx, pool, facA, "Audit Facility A", orgID)
	seedOrgFacility(ctx, pool, facB, "Audit Facility B", orgID)
	seedOrgServiceUnit(ctx, pool, unitA, facA, "Poli Umum", "PU")

	appUserID := uuid.NewString()
	if err := seedAppUser(ctx, pool, appUserID, "audit-facility-thread"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}
	ah := scopedHandler(pool).WithAudit(auditSvc)
	actor := dbScopedActor(t, pool, appUserID)
	adminCall := func(method, path, body string, fn func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
		rec := httptest.NewRecorder()
		fn(rec, req)
		return rec
	}

	// 1. facility.created through the admin handler (new facility C).
	marker := "Audit Facility C " + uuid.NewString()[:8]
	shortCode := "E2E" + strings.ReplaceAll(uuid.NewString(), "-", "")[:6]
	body := `{"name":"` + marker + `","type":"puskesmas","address":"Jl. Audit","kecamatan":"Kecamatan","kabupaten_kota":"Kabupaten","provinsi":"Provinsi","phone":"08123456789","total_beds":1,"available_beds":1,"short_code":"` + shortCode + `"}`
	if rec := adminCall(http.MethodPost, "/api/v1/admin/facilities", body, ah.CreateFacility); rec.Code != http.StatusCreated {
		t.Fatalf("create facility: got %d want 201: %s", rec.Code, rec.Body.String())
	}
	var facC string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM facilities WHERE name = $1`, marker).Scan(&facC); err != nil {
		t.Fatalf("read created facility id: %v", err)
	}

	// 2. schedule.created through the admin handler (facility A).
	date, aptTime := tomorrowSlot()
	schedBody, _ := json.Marshal(map[string]any{
		"facility_id":       facA,
		"service_unit_id":   unitA,
		"schedule_date":     date,
		"start_time":        "09:00",
		"end_time":          "12:00",
		"slot_minutes":      30,
		"capacity_per_slot": 3,
	})
	if rec := adminCall(http.MethodPost, "/api/v1/admin/schedules", string(schedBody), ah.CreateSchedule); rec.Code != http.StatusCreated {
		t.Fatalf("create schedule: got %d want 201: %s", rec.Code, rec.Body.String())
	}
	var schedID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM practitioner_schedules WHERE facility_id = $1`, facA).Scan(&schedID); err != nil {
		t.Fatalf("read created schedule id: %v", err)
	}

	// 3. appointment.created + consent.granted through booking.
	stub := &engineRuleQueueService{pool: pool, facilityActive: true}
	bh := NewBookingHandler(pool, nil).
		WithAudit(auditSvc).
		WithQueueService(stub).
		WithCheckinLimiter(limiter.NewRateLimiter(10, 1*time.Minute))
	apptID, code := bookConsentedAppointment(t, bh, facA, unitA, schedID, aptTime, "081234567890")

	// 4. appointment.checked_in through check-in.
	if rec := checkInViaHandler(t, bh, apptID, code); rec.Code != http.StatusOK {
		t.Fatalf("check-in: got %d want 200: %s", rec.Code, rec.Body.String())
	}

	// 5. consent.withdrawn through the patient portal.
	ph := NewPatientHandler(pool, nil).WithAudit(auditSvc)
	if rec := dispatchWithdraw(ph, `{"checkin_code":"`+code+`","patient_phone":"081234567890"}`); rec.Code != http.StatusOK {
		t.Fatalf("withdraw: got %d want 200: %s", rec.Code, rec.Body.String())
	}

	// 6. facility.list (multi-facility) must stay NULL by design.
	if rec := adminCall(http.MethodGet, "/api/v1/admin/facilities", "", ah.ListFacilities); rec.Code != http.StatusOK {
		t.Fatalf("list facilities: got %d want 200: %s", rec.Code, rec.Body.String())
	}

	// Every facility-scoped write above must carry its facility UUID.
	cases := []struct {
		action string
		want   string
	}{
		{"facility.created", facC},
		{"schedule.created", facA},
		{"appointment.created", facA},
		{"consent.granted", facA},
		{"appointment.checked_in", facA},
		{"consent.withdrawn", facA},
	}
	for _, tc := range cases {
		var got *string
		if err := pool.QueryRow(ctx,
			`SELECT facility_id::text FROM audit_events WHERE action = $1 ORDER BY occurred_at DESC LIMIT 1`,
			tc.action).Scan(&got); err != nil {
			t.Errorf("action %s: no audit row: %v", tc.action, err)
			continue
		}
		if got == nil || *got != tc.want {
			fac := "<nil>"
			if got != nil {
				fac = *got
			}
			t.Errorf("action %s: facility_id=%s, want %s", tc.action, fac, tc.want)
		}
	}

	// The multi-facility list event must NOT attribute a facility.
	var listFac *string
	if err := pool.QueryRow(ctx,
		`SELECT facility_id::text FROM audit_events WHERE action = 'facility.list' ORDER BY occurred_at DESC LIMIT 1`,
	).Scan(&listFac); err != nil {
		t.Errorf("facility.list: no audit row: %v", err)
	} else if listFac != nil {
		t.Errorf("facility.list: facility_id=%s, want NULL", *listFac)
	}

	// The reader's filter must now return what it promises: the five
	// facility-A events above (facility.created belongs to the newly
	// created facility C, so it answers the C filter instead), and nothing
	// for facility B. (The audit.list self-audit rows carry NULL
	// facility_id, so they cannot pollute a filtered result.)
	auditH := NewAuditHandler(pool).WithAudit(auditSvc)
	call := func(query string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/audit-events"+query, nil)
		rec := httptest.NewRecorder()
		auditH.ListAuditEvents(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var resp struct {
			Total int `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal list response: %v", err)
		}
		return resp.Total
	}
	if total := call("?facility_id=" + facA); total < 5 {
		t.Errorf("facility filter A: total=%d, want >= 5", total)
	}
	if total := call("?facility_id=" + facC); total != 1 {
		t.Errorf("facility filter C: total=%d, want 1", total)
	}
	if total := call("?facility_id=" + facB); total != 0 {
		t.Errorf("facility filter B: total=%d, want 0", total)
	}
}
