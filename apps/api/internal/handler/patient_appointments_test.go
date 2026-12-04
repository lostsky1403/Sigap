package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// dispatchMyAppointments drives the appointments list endpoint with a given
// actor bound to the request context.
func dispatchMyAppointments(h *PatientHandler, actor identity.Actor) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/patient/appointments", nil)
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	h.ListMyAppointments(rec, req)
	return rec
}

// seedCitizenAppUser inserts an active app_users row to satisfy the
// appointments.patient_account_id FK. The subject column is left NULL: the
// actor under test is constructed directly, not resolved from the DB.
func seedCitizenAppUser(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	id := uuid.NewString()
	_, err := pool.Exec(ctx,
		`INSERT INTO app_users (id, email, display_name, status)
		 VALUES ($1, $2, 'Citizen Test', 'active')
		 ON CONFLICT (id) DO NOTHING`, id, id+"@test.local")
	return id, err
}

// seedAppointmentForOwner inserts one appointment. ownerID may be nil for the
// anonymous (NULL patient_account_id) state.
func seedAppointmentForOwner(
	ctx context.Context,
	pool *pgxpool.Pool,
	facilityID, serviceUnitID string,
	ownerID *string,
	at time.Time,
	code string,
) (string, error) {
	apptID := uuid.NewString()
	_, err := pool.Exec(ctx,
		`INSERT INTO appointments
		   (id, facility_id, service_unit_id, patient_display_name,
		    patient_phone, appointment_time, status, checkin_code, patient_account_id)
		 -- Each seeded appointment needs a distinct phone: 0012's WIB unique
		 -- index forbids two active bookings with the same facility+phone on the
		 -- same service day, and these fixtures deliberately share a facility
		 -- and are only hours apart. The checkin code makes the phone unique
		 -- without changing what the ownership/ordering assertions verify.
		 VALUES ($1, $2, $3, 'Citizen Test', '08555' || $5, $4, 'scheduled', $5, $6)`,
		apptID, facilityID, serviceUnitID, at, code, ownerID)
	return apptID, err
}

// seedListFixture creates one facility and one service unit for the ownership
// scope test. Returns the two ids and a cleanup function.
func seedListFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (facilityID, serviceUnitID string, cleanup func()) {
	t.Helper()
	facilityID = uuid.NewString()
	serviceUnitID = uuid.NewString()

	if _, err := pool.Exec(ctx,
		`INSERT INTO facilities (id, name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		 VALUES ($1, 'List Fac', 'puskesmas', 'Addr', 'Kec', 'Kab', 'Prov', '000', 'LF')
		 ON CONFLICT (id) DO NOTHING`, facilityID); err != nil {
		t.Fatalf("seed facility: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO service_units (id, facility_id, name)
		 VALUES ($1, $2, 'List Unit')
		 ON CONFLICT (id) DO NOTHING`, serviceUnitID, facilityID); err != nil {
		t.Fatalf("seed service_unit: %v", err)
	}

	cleanup = func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM service_units WHERE id = $1`, serviceUnitID)
		pool.Exec(ctx, `DELETE FROM facilities WHERE id = $1`, facilityID)
	}
	return facilityID, serviceUnitID, cleanup
}

// --- Non-DB: the ownership guard fires before any pool access ---

func TestListMyAppointments_Unauthenticated_Returns401(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	rec := dispatchMyAppointments(h, identity.Actor{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for no actor, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestListMyAppointments_StaffActor_Returns401(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	// A staff actor holds a permission key, so PatientAccountID() must fail
	// closed even though AppUserID is populated.
	staff := identity.Actor{
		Type:        identity.ActorUser,
		UserID:      "test-staff",
		AppUserID:   uuid.NewString(),
		Permissions: []string{"appointment.read"},
	}
	rec := dispatchMyAppointments(h, staff)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for staff actor, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestListMyAppointments_DevActor_Returns401(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	dev := identity.Actor{
		Type:      identity.ActorDev,
		UserID:    "dev",
		AppUserID: uuid.NewString(),
		IsDev:     true,
	}
	rec := dispatchMyAppointments(h, dev)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for dev actor, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Integration: account scoping (gated on SIGAP_DATABASE_URL) ---

// decodeAppointmentList decodes the wire `data` array of a successful list
// response. It returns nil when the backend answered `data: null`.
func decodeAppointmentList(t *testing.T, rec *httptest.ResponseRecorder) []PatientAppointment {
	t.Helper()
	var body struct {
		Success bool                 `json:"success"`
		Data    []PatientAppointment `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !body.Success {
		t.Fatalf("expected success=true, got %v", body.Success)
	}
	return body.Data
}

func TestListMyAppointments_ReturnsOnlyOwned(t *testing.T) {
	pool, h := setupPatientTest(t)
	ctx := context.Background()

	facilityID, serviceUnitID, cleanupFixture := seedListFixture(t, ctx, pool)
	defer cleanupFixture()

	ownerID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed owner app_user: %v", err)
	}
	otherID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed other app_user: %v", err)
	}

	base := time.Now().UTC()
	ownedAppt, err := seedAppointmentForOwner(ctx, pool, facilityID, serviceUnitID, &ownerID, base, "OWNED1")
	if err != nil {
		t.Fatalf("seed owned appointment: %v", err)
	}
	otherAppt, err := seedAppointmentForOwner(ctx, pool, facilityID, serviceUnitID, &otherID, base.Add(time.Hour), "OTHER1")
	if err != nil {
		t.Fatalf("seed other appointment: %v", err)
	}
	anonAppt, err := seedAppointmentForOwner(ctx, pool, facilityID, serviceUnitID, nil, base.Add(2*time.Hour), "ANON01")
	if err != nil {
		t.Fatalf("seed anonymous appointment: %v", err)
	}

	t.Cleanup(func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM appointments WHERE id = $1`, ownedAppt)
		pool.Exec(ctx, `DELETE FROM appointments WHERE id = $1`, otherAppt)
		pool.Exec(ctx, `DELETE FROM appointments WHERE id = $1`, anonAppt)
		pool.Exec(ctx, `DELETE FROM app_users WHERE id = $1`, ownerID)
		pool.Exec(ctx, `DELETE FROM app_users WHERE id = $1`, otherID)
	})

	actor := identity.Actor{Type: identity.ActorUser, UserID: "test-owner", AppUserID: ownerID}
	rec := dispatchMyAppointments(h, actor)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rows := decodeAppointmentList(t, rec)
	if len(rows) != 1 {
		t.Fatalf("expected exactly 1 owned appointment, got %d", len(rows))
	}
	if rows[0].ID != ownedAppt {
		t.Errorf("expected only the owned appointment %s, got %s", ownedAppt, rows[0].ID)
	}
	if rows[0].FacilityName != "List Fac" {
		t.Errorf("expected facility_name 'List Fac', got %q", rows[0].FacilityName)
	}
	if rows[0].ServiceUnitName != "List Unit" {
		t.Errorf("expected service_unit_name 'List Unit', got %q", rows[0].ServiceUnitName)
	}
	if rows[0].Status != "scheduled" {
		t.Errorf("expected appointment_status 'scheduled', got %q", rows[0].Status)
	}
}

func TestListMyAppointments_NewestFirst(t *testing.T) {
	pool, h := setupPatientTest(t)
	ctx := context.Background()

	facilityID, serviceUnitID, cleanupFixture := seedListFixture(t, ctx, pool)
	defer cleanupFixture()

	ownerID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed owner app_user: %v", err)
	}

	base := time.Now().UTC()
	older, err := seedAppointmentForOwner(ctx, pool, facilityID, serviceUnitID, &ownerID, base, "OLDER1")
	if err != nil {
		t.Fatalf("seed older appointment: %v", err)
	}
	newer, err := seedAppointmentForOwner(ctx, pool, facilityID, serviceUnitID, &ownerID, base.Add(3*time.Hour), "NEWER1")
	if err != nil {
		t.Fatalf("seed newer appointment: %v", err)
	}

	t.Cleanup(func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM appointments WHERE id = $1`, older)
		pool.Exec(ctx, `DELETE FROM appointments WHERE id = $1`, newer)
		pool.Exec(ctx, `DELETE FROM app_users WHERE id = $1`, ownerID)
	})

	actor := identity.Actor{Type: identity.ActorUser, UserID: "test-owner", AppUserID: ownerID}
	rec := dispatchMyAppointments(h, actor)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rows := decodeAppointmentList(t, rec)
	if len(rows) != 2 {
		t.Fatalf("expected 2 appointments, got %d", len(rows))
	}
	if rows[0].ID != newer || rows[1].ID != older {
		t.Errorf("expected newest first (newer=%s, older=%s), got %s then %s", newer, older, rows[0].ID, rows[1].ID)
	}
}

func TestListMyAppointments_EmptyReturnsEmptyList(t *testing.T) {
	pool, h := setupPatientTest(t)
	ctx := context.Background()

	ownerID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed owner app_user: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM app_users WHERE id = $1`, ownerID)
	})

	actor := identity.Actor{Type: identity.ActorUser, UserID: "test-owner", AppUserID: ownerID}
	rec := dispatchMyAppointments(h, actor)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rows := decodeAppointmentList(t, rec)
	if rows == nil {
		t.Fatalf("expected an empty array (not null), got nil")
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 appointments, got %d", len(rows))
	}
}

// --- Claim (P-14): link an anonymous appointment by code + phone ---

// dispatchClaim drives the claim endpoint with a given actor and JSON body.
func dispatchClaim(h *PatientHandler, actor identity.Actor, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/patient/appointments/claim", strings.NewReader(body))
	req = req.WithContext(identity.ContextWithActor(req.Context(), actor))
	rec := httptest.NewRecorder()
	h.ClaimAppointment(rec, req)
	return rec
}

// citizenActor builds a grant-free authenticated user for the given
// app_users id — the only actor shape that resolves to a patient account.
func citizenActor(appUserID string) identity.Actor {
	return identity.Actor{Type: identity.ActorUser, UserID: "test-citizen", AppUserID: appUserID}
}

// seedClaimAppointment inserts one appointment with an explicit
// digits-only phone. ownerID may be nil for the anonymous (NULL
// patient_account_id) state. Unlike seedAppointmentForOwner — whose phone
// is derived from the code and can contain letters — the claim tests need
// a real phone, because the claim proof compares it digits-only.
func seedClaimAppointment(
	ctx context.Context,
	pool *pgxpool.Pool,
	facilityID, serviceUnitID, code, phone string,
	ownerID *string,
	at time.Time,
) (string, error) {
	apptID := uuid.NewString()
	_, err := pool.Exec(ctx,
		`INSERT INTO appointments
		   (id, facility_id, service_unit_id, patient_display_name,
		    patient_phone, appointment_time, status, checkin_code, patient_account_id)
		 VALUES ($1, $2, $3, 'Citizen Test', $4, $5, 'scheduled', $6, $7)`,
		apptID, facilityID, serviceUnitID, phone, at, code, ownerID)
	return apptID, err
}

// claimOwner reads back the patient_account_id of one appointment.
func claimOwner(t *testing.T, pool *pgxpool.Pool, apptID string) *string {
	t.Helper()
	var owner *string
	if err := pool.QueryRow(context.Background(),
		`SELECT patient_account_id FROM appointments WHERE id = $1`, apptID).Scan(&owner); err != nil {
		t.Fatalf("read claim owner: %v", err)
	}
	return owner
}

// claimAuditCount counts successful audit events for one appointment, the
// same baseline-relative shape as the P-11/P-12 audit assertions.
func claimAuditCount(t *testing.T, pool *pgxpool.Pool, action, resourceID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action = $1 AND resource_id = $2
		  AND metadata ->> 'status' = 'ok'`,
		action, resourceID).Scan(&n); err != nil {
		t.Fatalf("query audit %s: %v", action, err)
	}
	return n
}

// decodeClaim decodes the flat success payload of a claim response.
func decodeClaim(t *testing.T, rec *httptest.ResponseRecorder) ClaimedAppointment {
	t.Helper()
	var claimed ClaimedAppointment
	if err := json.Unmarshal(rec.Body.Bytes(), &claimed); err != nil {
		t.Fatalf("unmarshal claim response: %v (body %s)", err, rec.Body.String())
	}
	return claimed
}

// --- Non-DB: the auth and validation guards fire before any pool access ---

func TestClaimAppointment_Unauthenticated_Returns401(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	rec := dispatchClaim(h, identity.Actor{}, `{"checkin_code":"ABCDEF","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for no actor, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClaimAppointment_StaffActor_Returns401(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	staff := identity.Actor{
		Type:        identity.ActorUser,
		UserID:      "test-staff",
		AppUserID:   uuid.NewString(),
		Permissions: []string{"appointment.read"},
	}
	rec := dispatchClaim(h, staff, `{"checkin_code":"ABCDEF","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for staff actor, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClaimAppointment_DevActor_Returns401(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	dev := identity.Actor{
		Type:      identity.ActorDev,
		UserID:    "dev",
		AppUserID: uuid.NewString(),
		IsDev:     true,
	}
	rec := dispatchClaim(h, dev, `{"checkin_code":"ABCDEF","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for dev actor, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClaimAppointment_EmptyCode_Returns400(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	rec := dispatchClaim(h, citizenActor(uuid.NewString()), `{"checkin_code":"","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty code, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClaimAppointment_BadCodeChars_Returns400(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	rec := dispatchClaim(h, citizenActor(uuid.NewString()), `{"checkin_code":"ABC!EF","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad code chars, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClaimAppointment_EmptyPhone_Returns400(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	rec := dispatchClaim(h, citizenActor(uuid.NewString()), `{"checkin_code":"ABCDEF","patient_phone":""}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty phone, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClaimAppointment_ShortPhone_Returns400(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	rec := dispatchClaim(h, citizenActor(uuid.NewString()), `{"checkin_code":"ABCDEF","patient_phone":"08123"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short phone, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestClaimAppointment_MalformedJSON_Returns400(t *testing.T) {
	h := NewPatientHandler(nil, nil)
	rec := dispatchClaim(h, citizenActor(uuid.NewString()), `{not json`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed JSON, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Integration: claim behaviour (gated on SIGAP_DATABASE_URL) ---

// seedClaimFixture creates one facility + unit and one citizen owner, and
// returns the ids plus a cleanup that removes everything the test seeds.
func seedClaimFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (facilityID, serviceUnitID, ownerID string, cleanup func()) {
	t.Helper()
	facilityID, serviceUnitID, cleanupFixture := seedListFixture(t, ctx, pool)
	ownerID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed owner app_user: %v", err)
	}
	return facilityID, serviceUnitID, ownerID, func() {
		cleanupFixture()
		pool.Exec(context.Background(), `DELETE FROM app_users WHERE id = $1`, ownerID)
	}
}

func TestClaimAppointment_UnknownCode_Returns404(t *testing.T) {
	_, h := setupPatientTest(t)
	ownerID := uuid.NewString()
	rec := dispatchClaim(h, citizenActor(ownerID), `{"checkin_code":"ZZZZZZ","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown code, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Kode tidak ditemukan") {
		t.Errorf("expected not-found copy, got %s", rec.Body.String())
	}
}

func TestClaimAppointment_WrongPhone_Returns403(t *testing.T) {
	pool, h := setupPatientTest(t)
	h = h.WithAudit(audit.NewService(pool))
	ctx := context.Background()
	facilityID, serviceUnitID, ownerID, cleanup := seedClaimFixture(t, ctx, pool)
	defer cleanup()

	apptID, err := seedClaimAppointment(ctx, pool, facilityID, serviceUnitID, "WRONG1", "081234567890", nil, time.Now().UTC().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("seed anonymous appointment: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM appointments WHERE id = $1`, apptID)
	})

	rec := dispatchClaim(h, citizenActor(ownerID), `{"checkin_code":"WRONG1","patient_phone":"089999999999"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong phone, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Nomor HP tidak cocok") {
		t.Errorf("expected phone-mismatch copy, got %s", rec.Body.String())
	}
	// Fail-closed: a wrong-phone attempt must not link anything.
	if got := claimOwner(t, pool, apptID); got != nil {
		t.Errorf("wrong-phone claim linked the appointment to %s", *got)
	}
}

func TestClaimAppointment_SuccessLinksAndAudits(t *testing.T) {
	pool, h := setupPatientTest(t)
	h = h.WithAudit(audit.NewService(pool))
	ctx := context.Background()
	facilityID, serviceUnitID, ownerID, cleanup := seedClaimFixture(t, ctx, pool)
	defer cleanup()

	apptID, err := seedClaimAppointment(ctx, pool, facilityID, serviceUnitID, "CLAIM1", "081234567890", nil, time.Now().UTC().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("seed anonymous appointment: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM appointments WHERE id = $1`, apptID)
	})

	// The phone may arrive formatted; booking stores the canonical +62
	// form (P-17), so the claim canonicalises the same way and must
	// still match.
	rec := dispatchClaim(h, citizenActor(ownerID), `{"checkin_code":"CLAIM1","patient_phone":"0812 3456 7890"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	claimed := decodeClaim(t, rec)
	if claimed.ID != apptID {
		t.Errorf("expected appointment_id %s, got %s", apptID, claimed.ID)
	}
	if claimed.FacilityName != "List Fac" {
		t.Errorf("expected facility_name 'List Fac', got %q", claimed.FacilityName)
	}
	if claimed.Status != "scheduled" {
		t.Errorf("expected appointment_status 'scheduled', got %q", claimed.Status)
	}
	if got := claimOwner(t, pool, apptID); got == nil || *got != ownerID {
		t.Errorf("expected owner %s, got %v", ownerID, got)
	}
	if n := claimAuditCount(t, pool, "appointment.claimed", apptID); n != 1 {
		t.Errorf("expected exactly 1 appointment.claimed audit event, got %d", n)
	}

	// Idempotent: claiming the same appointment again as the same owner
	// answers 200 and writes no second audit event.
	rec = dispatchClaim(h, citizenActor(ownerID), `{"checkin_code":"CLAIM1","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for idempotent re-claim, got %d: %s", rec.Code, rec.Body.String())
	}
	if n := claimAuditCount(t, pool, "appointment.claimed", apptID); n != 1 {
		t.Errorf("expected still 1 appointment.claimed audit event after re-claim, got %d", n)
	}
}

// TestClaimAppointment_CrossFormatPhoneMatches (P-17): the stored phone
// may be a pre-P-17 digits-only row ("0812...") while the citizen claims
// with the international spelling ("+62..."), or vice versa. Both sides
// are canonicalised to +62 before comparing, so a legitimate claim must
// not fail on formatting. Negative control: the same test with a
// genuinely different number still 403s (see WrongPhone test above).
func TestClaimAppointment_CrossFormatPhoneMatches(t *testing.T) {
	pool, h := setupPatientTest(t)
	h = h.WithAudit(audit.NewService(pool))
	ctx := context.Background()
	facilityID, serviceUnitID, ownerID, cleanup := seedClaimFixture(t, ctx, pool)
	defer cleanup()

	// Seeded in the legacy digits-only form, as a pre-P-17 booking stored it.
	apptID, err := seedClaimAppointment(ctx, pool, facilityID, serviceUnitID, "XFORM1", "081234567890", nil, time.Now().UTC().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("seed anonymous appointment: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM appointments WHERE id = $1`, apptID)
	})

	rec := dispatchClaim(h, citizenActor(ownerID), `{"checkin_code":"XFORM1","patient_phone":"+6281234567890"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for +62 claim of an 08 booking, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := claimOwner(t, pool, apptID); got == nil || *got != ownerID {
		t.Errorf("expected owner %s, got %v", ownerID, got)
	}
}

func TestClaimAppointment_AlreadyOwnedByOther_Returns409(t *testing.T) {
	pool, h := setupPatientTest(t)
	h = h.WithAudit(audit.NewService(pool))
	ctx := context.Background()
	facilityID, serviceUnitID, ownerID, cleanup := seedClaimFixture(t, ctx, pool)
	defer cleanup()
	otherID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed other app_user: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM app_users WHERE id = $1`, otherID)
	})

	apptID, err := seedClaimAppointment(ctx, pool, facilityID, serviceUnitID, "OWNED9", "081234567890", &ownerID, time.Now().UTC().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("seed owned appointment: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM appointments WHERE id = $1`, apptID)
	})

	rec := dispatchClaim(h, citizenActor(otherID), `{"checkin_code":"OWNED9","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for already-owned appointment, got %d: %s", rec.Code, rec.Body.String())
	}
	// The owner must not change.
	if got := claimOwner(t, pool, apptID); got == nil || *got != ownerID {
		t.Errorf("expected owner to stay %s, got %v", ownerID, got)
	}
}

func TestClaimAppointment_FoldedCodeFallback(t *testing.T) {
	pool, h := setupPatientTest(t)
	ctx := context.Background()
	facilityID, serviceUnitID, ownerID, cleanup := seedClaimFixture(t, ctx, pool)
	defer cleanup()

	// The stored code contains O; the citizen types 0. The generator
	// never produces O or 0, but the folded fallback exists exactly for
	// this transcription pair, as in the status lookup.
	apptID, err := seedClaimAppointment(ctx, pool, facilityID, serviceUnitID, "ABCODE", "081234567890", nil, time.Now().UTC().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("seed anonymous appointment: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM appointments WHERE id = $1`, apptID)
	})

	rec := dispatchClaim(h, citizenActor(ownerID), `{"checkin_code":"ABC0DE","patient_phone":"081234567890"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for folded code, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := claimOwner(t, pool, apptID); got == nil || *got != ownerID {
		t.Errorf("expected owner %s after folded claim, got %v", ownerID, got)
	}
}

func TestClaimAppointment_ConcurrentClaims_OneWins(t *testing.T) {
	pool, h := setupPatientTest(t)
	ctx := context.Background()
	facilityID, serviceUnitID, ownerID, cleanup := seedClaimFixture(t, ctx, pool)
	defer cleanup()
	otherID, err := seedCitizenAppUser(ctx, pool)
	if err != nil {
		t.Fatalf("seed other app_user: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM app_users WHERE id = $1`, otherID)
	})

	apptID, err := seedClaimAppointment(ctx, pool, facilityID, serviceUnitID, "RACE01", "081234567890", nil, time.Now().UTC().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("seed anonymous appointment: %v", err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM appointments WHERE id = $1`, apptID)
	})

	// Two citizens claim the same code at the same time. The guarded
	// UPDATE admits exactly one; the loser gets 409, never a second
	// owner. A fresh rate limiter per handler avoids the shared 30/min
	// budget interfering with the assertion.
	var wg sync.WaitGroup
	results := make([]int, 2)
	for i, id := range []string{ownerID, otherID} {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			rec := dispatchClaim(h, citizenActor(id), `{"checkin_code":"RACE01","patient_phone":"081234567890"}`)
			results[i] = rec.Code
		}(i, id)
	}
	wg.Wait()

	wins, conflicts := 0, 0
	for _, code := range results {
		switch code {
		case http.StatusOK:
			wins++
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("unexpected claim status %d, want one 200 and one 409", code)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected exactly one 200 and one 409, got wins=%d conflicts=%d (%v)", wins, conflicts, results)
	}
	owner := claimOwner(t, pool, apptID)
	if owner == nil || (*owner != ownerID && *owner != otherID) {
		t.Fatalf("expected the winner to own the appointment, got %v", owner)
	}
}
