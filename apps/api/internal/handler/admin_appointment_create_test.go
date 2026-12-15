package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// ---------------------------------------------------------------------------
// P-19: an operator books an appointment on a patient's behalf.
//
// The `appointment.manage` description always claimed "Create, update, and
// cancel appointments", but before P-19 there was no POST
// /api/v1/admin/appointments at all — the router answered 405 and the only
// appointment writes were PATCH status. These tests pin the new endpoint:
// the shared creation path (schedule validation, atomic slot capacity,
// consent row in the same transaction), the operator authorization (manage
// at the TARGET facility), and the options list that only ever offers
// manageable facilities.
// ---------------------------------------------------------------------------

// p19SuperAdmin seeds a global super admin and returns a handler + actor.
func p19SuperAdmin(t *testing.T, pool *pgxpool.Pool, ctx context.Context) (*AdminHandler, identity.Actor) {
	t.Helper()
	appUserID := uuid.NewString()
	if err := seedAppUser(ctx, pool, appUserID, "p19-super-admin"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}
	return scopedHandler(pool), dbScopedActor(t, pool, appUserID)
}

func countAppointments(t *testing.T, pool *pgxpool.Pool, ctx context.Context) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM appointments`).Scan(&n); err != nil {
		t.Fatalf("count appointments: %v", err)
	}
	return n
}

// p19CreateBody builds a valid admin-create request body.
func p19CreateBody(fac, unit, sched, aptTime, phone string, consent bool) string {
	b, _ := json.Marshal(map[string]any{
		"facility_id":              fac,
		"service_unit_id":          unit,
		"practitioner_schedule_id": sched,
		"patient_display_name":     "Pasien Operator",
		"patient_phone":            phone,
		"appointment_time":         aptTime,
		"consent_given":            consent,
	})
	return string(b)
}

func TestCreateAppointment_Success(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()
	auditSvc := audit.NewService(pool)

	facA, unitA, schedA, aptTime := seedCapacitySchedule(t, pool, 3)

	appUserID := uuid.NewString()
	if err := seedAppUser(ctx, pool, appUserID, "p19-create-success"); err != nil {
		t.Fatalf("seed app user: %v", err)
	}
	if err := seedGlobalSuperAdminRole(ctx, pool, appUserID); err != nil {
		t.Fatalf("seed global super admin: %v", err)
	}
	ah := scopedHandler(pool).WithAudit(auditSvc)
	actor := dbScopedActor(t, pool, appUserID)

	body, _ := json.Marshal(map[string]any{
		"facility_id":              facA,
		"service_unit_id":          unitA,
		"practitioner_schedule_id": schedA,
		"patient_display_name":     "Siti Operator",
		"patient_phone":            "0812-3456-7890",
		"appointment_time":         aptTime,
		"consent_given":            true,
		"notes":                    "Dibuatkan operator via telepon",
	})
	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments", string(body), actor)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			ID          string `json:"id"`
			CheckinCode string `json:"checkin_code"`
			Status      string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	if resp.Data.ID == "" || len(resp.Data.CheckinCode) != 6 || resp.Data.Status != "scheduled" {
		t.Fatalf("unexpected create payload: %+v", resp.Data)
	}

	// The appointment row carries the canonical phone (P-17), sealed
	// since Fase 3 slice 1 (plaintext column NULL, envelope decrypts
	// to the canonical form), and no patient account: the citizen
	// claims it later with code + phone.
	var storedPhonePlain, storedPhoneEnc, storedStatus *string
	var accountID *string
	if err := pool.QueryRow(ctx,
		`SELECT patient_phone, patient_phone_enc, status, patient_account_id FROM appointments WHERE id = $1`,
		resp.Data.ID).Scan(&storedPhonePlain, &storedPhoneEnc, &storedStatus, &accountID); err != nil {
		t.Fatalf("read appointment: %v", err)
	}
	if storedPhonePlain != nil {
		t.Errorf("patient_phone plaintext=%q, want NULL (sealed)", *storedPhonePlain)
	}
	storedPhone, err := decField("appointments", "patient_phone", storedPhoneEnc, storedPhonePlain)
	if err != nil {
		t.Fatalf("decrypt patient_phone: %v", err)
	}
	if storedPhone != "+6281234567890" {
		t.Errorf("patient_phone=%q, want +6281234567890", storedPhone)
	}
	if storedStatus == nil || *storedStatus != "scheduled" {
		t.Errorf("status=%v, want scheduled", storedStatus)
	}
	if accountID != nil {
		t.Errorf("patient_account_id=%v, want NULL (claimed later via P-14)", *accountID)
	}

	// The P-18 consent row exists in the same transaction, granted, v1.
	var consentCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM patient_consents
		  WHERE appointment_id = $1 AND purpose = 'appointment'
		    AND text_version = 'v1' AND withdrawn_at IS NULL
		    AND patient_phone IS NULL AND patient_phone_enc IS NOT NULL`,
		resp.Data.ID).Scan(&consentCount); err != nil {
		t.Fatalf("count consent rows: %v", err)
	}
	if consentCount != 1 {
		t.Errorf("consent rows=%d, want 1", consentCount)
	}

	// Both audit events carry the facility (P-18 follow-up threading).
	for _, action := range []string{"appointment.created", "consent.granted"} {
		var got *string
		if err := pool.QueryRow(ctx,
			`SELECT facility_id::text FROM audit_events WHERE action = $1 ORDER BY occurred_at DESC LIMIT 1`,
			action).Scan(&got); err != nil {
			t.Errorf("action %s: no audit row: %v", action, err)
			continue
		}
		if got == nil || *got != facA {
			fac := "<nil>"
			if got != nil {
				fac = *got
			}
			t.Errorf("action %s: facility_id=%s, want %s", action, fac, facA)
		}
	}
}

func TestCreateAppointment_RequiresConsent(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA, unitA, schedA, aptTime := seedCapacitySchedule(t, pool, 3)
	ah, actor := p19SuperAdmin(t, pool, ctx)

	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments",
		p19CreateBody(facA, unitA, schedA, aptTime, "081200011122", false), actor)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create without consent: got %d want 400: %s", rec.Code, rec.Body.String())
	}
	if n := countAppointments(t, pool, ctx); n != 0 {
		t.Errorf("appointments=%d after refused create, want 0", n)
	}
}

func TestCreateAppointment_InvalidPhone(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA, unitA, schedA, aptTime := seedCapacitySchedule(t, pool, 3)
	ah, actor := p19SuperAdmin(t, pool, ctx)

	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments",
		p19CreateBody(facA, unitA, schedA, aptTime, "0812-ABC-7890", true), actor)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create with invalid phone: got %d want 400: %s", rec.Code, rec.Body.String())
	}
	if n := countAppointments(t, pool, ctx); n != 0 {
		t.Errorf("appointments=%d after refused create, want 0", n)
	}
}

func TestCreateAppointment_ScopedOperator(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA, unitA, schedA, aptTime := seedCapacitySchedule(t, pool, 3)
	// Facility B: same date, same slot shape, managed by nobody here.
	date, _ := tomorrowSlot()
	orgB := uuid.NewString()
	facB := uuid.NewString()
	unitB := uuid.NewString()
	schedB := uuid.NewString()
	seedOrganization(ctx, pool, orgB, "P19 Org B", "Jawa Barat")
	seedOrgFacility(ctx, pool, facB, "P19 Facility B", orgB)
	seedOrgServiceUnit(ctx, pool, unitB, facB, "Poli Umum", "PU")
	seedOrgSchedule(ctx, pool, schedB, facB, unitB, date)

	operatorID := uuid.NewString()
	if err := seedAppUser(ctx, pool, operatorID, "p19-operator-a"); err != nil {
		t.Fatalf("seed operator: %v", err)
	}
	if err := seedUserRoles(ctx, pool, operatorID, facA, []string{
		"appointment.read", "appointment.manage",
	}); err != nil {
		t.Fatalf("seed operator role: %v", err)
	}
	// The operator also READS facility B — the mixed-actor shape: read at
	// B must not widen into manage at B.
	if err := seedUserRoles(ctx, pool, operatorID, facB, []string{
		"appointment.read",
	}); err != nil {
		t.Fatalf("seed operator read role at B: %v", err)
	}
	ah := scopedHandler(pool)
	actor := dbScopedActor(t, pool, operatorID)

	// Own facility: allowed.
	if rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments",
		p19CreateBody(facA, unitA, schedA, aptTime, "081200033344", true), actor); rec.Code != http.StatusOK {
		t.Fatalf("create at own facility: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	// Other facility: refused, and nothing is written there.
	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments",
		p19CreateBody(facB, unitB, schedB, aptTime, "081200055566", true), actor)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create at other facility: got %d want 403: %s", rec.Code, rec.Body.String())
	}
	var countB int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM appointments WHERE facility_id = $1`, facB).Scan(&countB); err != nil {
		t.Fatalf("count appointments at B: %v", err)
	}
	if countB != 0 {
		t.Errorf("appointments at B=%d, want 0", countB)
	}
}

func TestCreateAppointment_ReadOnlyDenied(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA, unitA, schedA, aptTime := seedCapacitySchedule(t, pool, 3)

	readerID := uuid.NewString()
	if err := seedAppUser(ctx, pool, readerID, "p19-reader-a"); err != nil {
		t.Fatalf("seed reader: %v", err)
	}
	if err := seedUserRoles(ctx, pool, readerID, facA, []string{"appointment.read"}); err != nil {
		t.Fatalf("seed reader role: %v", err)
	}
	ah := scopedHandler(pool)
	actor := dbScopedActor(t, pool, readerID)

	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments",
		p19CreateBody(facA, unitA, schedA, aptTime, "081200077788", true), actor)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create as reader: got %d want 403: %s", rec.Code, rec.Body.String())
	}
	if n := countAppointments(t, pool, ctx); n != 0 {
		t.Errorf("appointments=%d after refused create, want 0", n)
	}
}

func TestCreateAppointment_SlotFullAndDuplicatePatient(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	// Capacity 1: the slot-full case needs exactly one seat.
	facA, unitA, schedA, aptTime := seedCapacitySchedule(t, pool, 1)
	ah, actor := p19SuperAdmin(t, pool, ctx)

	post := func(phone string) (int, string) {
		t.Helper()
		rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments",
			p19CreateBody(facA, unitA, schedA, aptTime, phone, true), actor)
		var parsed struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
		return rec.Code, parsed.Error
	}

	// First booking takes the only seat.
	if code, _ := post("081200011100"); code != http.StatusOK {
		t.Fatalf("first create: got %d want 200", code)
	}
	// A different patient for the same slot: 409, slot full.
	if code, msg := post("081200022200"); code != http.StatusConflict || msg != "Slot jadwal sudah penuh. Silakan pilih jadwal lain." {
		t.Fatalf("second patient same slot: got %d %q, want 409 slot-full", code, msg)
	}

	// Same patient, a DIFFERENT slot the same day: the per-patient
	// per-facility-per-day index refuses, not the slot capacity.
	// (Seeded schedule is 09:00-12:00 in 30-minute slots; 10:30 WIB is
	// the next slot after the 10:00 one used above.)
	slot2 := strings.Replace(aptTime, "T10:00", "T10:30", 1)
	if slot2 == aptTime {
		t.Fatalf("could not derive a second slot from aptTime %q", aptTime)
	}
	body, _ := json.Marshal(map[string]any{
		"facility_id":              facA,
		"service_unit_id":          unitA,
		"practitioner_schedule_id": schedA,
		"patient_display_name":     "Pasien Slot",
		"patient_phone":            "081200011100",
		"appointment_time":         slot2,
		"consent_given":            true,
	})
	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments", string(body), actor)
	if rec.Code != http.StatusConflict {
		t.Fatalf("same patient second slot: got %d want 409: %s", rec.Code, rec.Body.String())
	}
	var parsed struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	if parsed.Error != "Pasien sudah memiliki janji temu di fasilitas ini pada hari tersebut." {
		t.Errorf("duplicate message=%q, want the operator wording (\"Pasien sudah...\")", parsed.Error)
	}
}

func TestCreateAppointment_InactiveFacility(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA, unitA, schedA, aptTime := seedCapacitySchedule(t, pool, 3)
	ah, actor := p19SuperAdmin(t, pool, ctx)

	if _, err := pool.Exec(ctx, `UPDATE facilities SET is_active = false WHERE id = $1`, facA); err != nil {
		t.Fatalf("deactivate facility: %v", err)
	}
	rec := adminScopeRequest(t, ah, http.MethodPost, "/api/v1/admin/appointments",
		p19CreateBody(facA, unitA, schedA, aptTime, "081200099900", true), actor)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create at inactive facility: got %d want 400: %s", rec.Code, rec.Body.String())
	}
	if n := countAppointments(t, pool, ctx); n != 0 {
		t.Errorf("appointments=%d after refused create, want 0", n)
	}
}

func TestListAppointmentOptions_ManageOnly(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facA, _, _, _ := seedCapacitySchedule(t, pool, 3)
	orgB := uuid.NewString()
	facB := uuid.NewString()
	unitB := uuid.NewString()
	seedOrganization(ctx, pool, orgB, "P19 Options Org B", "Jawa Barat")
	seedOrgFacility(ctx, pool, facB, "P19 Options Facility B", orgB)
	seedOrgServiceUnit(ctx, pool, unitB, facB, "Poli Umum", "PU")

	operatorID := uuid.NewString()
	if err := seedAppUser(ctx, pool, operatorID, "p19-options-operator"); err != nil {
		t.Fatalf("seed operator: %v", err)
	}
	if err := seedUserRoles(ctx, pool, operatorID, facA, []string{
		"appointment.read", "appointment.manage",
	}); err != nil {
		t.Fatalf("seed operator role at A: %v", err)
	}
	if err := seedUserRoles(ctx, pool, operatorID, facB, []string{"appointment.read"}); err != nil {
		t.Fatalf("seed operator read role at B: %v", err)
	}
	ah := scopedHandler(pool)
	actor := dbScopedActor(t, pool, operatorID)

	rec := adminScopeRequest(t, ah, http.MethodGet, "/api/v1/admin/appointments/options", "", actor)
	if rec.Code != http.StatusOK {
		t.Fatalf("options: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Facilities []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"facilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal options: %v", err)
	}
	if len(resp.Data.Facilities) != 1 || resp.Data.Facilities[0].ID != facA {
		t.Fatalf("options facilities=%v, want exactly [%s]", resp.Data.Facilities, facA)
	}

	// A read-only actor at A gets an empty list, not a 403: the empty
	// list IS the answer ("you manage nowhere"), rendered by the UI as
	// a capability refusal.
	readerID := uuid.NewString()
	if err := seedAppUser(ctx, pool, readerID, "p19-options-reader"); err != nil {
		t.Fatalf("seed reader: %v", err)
	}
	if err := seedUserRoles(ctx, pool, readerID, facA, []string{"appointment.read"}); err != nil {
		t.Fatalf("seed reader role: %v", err)
	}
	reader := dbScopedActor(t, pool, readerID)
	rec = adminScopeRequest(t, ah, http.MethodGet, "/api/v1/admin/appointments/options", "", reader)
	if rec.Code != http.StatusOK {
		t.Fatalf("options as reader: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var resp2 struct {
		Data struct {
			Facilities []struct {
				ID string `json:"id"`
			} `json:"facilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("unmarshal options as reader: %v", err)
	}
	if len(resp2.Data.Facilities) != 0 {
		t.Fatalf("options as reader: %d facilities, want 0", len(resp2.Data.Facilities))
	}
}
